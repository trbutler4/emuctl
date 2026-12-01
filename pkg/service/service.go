// Package service runs the emulators, the lease queue, the per-device adb
// forwarders and the HTTP API.
package service

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/trbutler4/emuctl/pkg/apkstore"
	"github.com/trbutler4/emuctl/pkg/config"
	dev "github.com/trbutler4/emuctl/pkg/device"
	"github.com/trbutler4/emuctl/pkg/emulator"
	"github.com/trbutler4/emuctl/pkg/lease"
	"github.com/trbutler4/emuctl/pkg/maestro"
	"github.com/trbutler4/emuctl/pkg/proxy"
	"github.com/trbutler4/emuctl/pkg/simulator"
)

// DeviceStatus is reported per device by GET /v1/devices.
type DeviceStatus struct {
	Name     string `json:"name"`
	Platform string `json:"platform"` // android | ios
	State    string `json:"state"`    // stopped | starting | booted | crashed | resetting
	// Serial is the adb serial on Android and the simulator UDID on iOS.
	Serial   string    `json:"serial"`
	ADB      string    `json:"adb,omitempty"` // host:port for `adb connect`, when exposed
	Profile  string    `json:"profile"`       // AVD profile, or the iOS device type
	Since    time.Time `json:"since"`
	Restarts int       `json:"restarts"`
	LastErr  string    `json:"last_error,omitempty"`
	APK      string    `json:"apk,omitempty"` // store key last installed by emuctl; cleared by wipe or ad hoc install
	// Checked is the last passing health check. Unverified counts
	// consecutive inconclusive checks since then.
	Checked    time.Time    `json:"checked,omitzero"`
	Unverified int          `json:"unverified,omitempty"`
	Holder     *lease.Lease `json:"holder,omitempty"`
}

type device struct {
	name string
	emu  devBackend
	fwd  *proxy.Forwarder
	mu   sync.Mutex
	st   DeviceStatus
	stop context.CancelFunc
	done chan struct{}
	wipe bool
	// ctl serializes start/halt/reset so two resets can never run two
	// supervisors (and two emulators) for one device.
	ctl sync.Mutex
	// maestro allows one Maestro run at a time on the device.
	maestroMu sync.Mutex
}

type devBackend = dev.Backend

// newBackend builds the backend for a configured device.
func newBackend(c *config.Config, name string) (devBackend, error) {
	if c.Devices[name].Platform == config.PlatformIOS {
		return simulator.New(c, name)
	}
	return emulator.New(c, name)
}

type Service struct {
	Cfg    *config.Config
	Log    *slog.Logger
	Leases *lease.Manager
	// Metrics serves /metrics. Version labels emuctl_build_info.
	Metrics *Metrics
	Version string
	APKs    *apkstore.Store
	devs    map[string]*device
	ctx     context.Context

	// Test hooks: replace adb install and the release/health adb operations.
	installFn func(ctx context.Context, device, path string) (string, error)
	opsFn     func(device string) deviceOps
	maestroFn func(ctx context.Context, work, device string, flows io.Reader, req maestro.Request) (maestro.Result, error)
}

func New(c *config.Config, log *slog.Logger) (*Service, error) {
	s := &Service{Cfg: c, Log: log, devs: map[string]*device{},
		APKs: &apkstore.Store{Dir: filepath.Join(c.StateDir, "apks")}, Version: "dev"}
	s.Metrics = newMetrics(s)
	s.Leases = lease.NewManager(c.Names(), c.TTL())
	s.Leases.Hooks = lease.Hooks{Granted: s.onGrant, Ended: s.onEnd}
	s.Leases.HoldOnEnd = true
	for _, name := range c.Names() {
		e, err := newBackend(c, name)
		if err != nil {
			return nil, err
		}
		cd := c.Devices[name]
		profile := cd.Profile
		if cd.Platform == config.PlatformIOS {
			profile = cd.DeviceType
		}
		d := &device{name: name, emu: e, st: DeviceStatus{Name: name, Platform: e.Platform(), State: "stopped",
			Serial: e.Serial(), Profile: profile, Since: time.Now()}}
		if em, ok := e.(*emulator.Emulator); ok && cd.ExposePort != 0 {
			d.st.ADB = net.JoinHostPort(c.Listen, strconv.Itoa(cd.ExposePort))
			d.fwd = &proxy.Forwarder{Listen: d.st.ADB, Target: fmt.Sprintf("127.0.0.1:%d", em.ADBPort()),
				Log: log.With("device", name), Allow: s.allow(name)}
		}
		s.devs[name] = d
		s.Leases.SetPlatform(name, e.Platform())
		// Nothing is granted until the device has booted.
		s.Leases.SetBusy(name, true)
	}
	return s, nil
}

// allow admits only the client IP of the device's current lease holder.
func (s *Service) allow(name string) func(string) bool {
	return func(ip string) bool {
		l, ok := s.Leases.Holder(name)
		return ok && sameIP(l.ClientIP, ip)
	}
}

func sameIP(a, b string) bool {
	pa, pb := net.ParseIP(a), net.ParseIP(b)
	return pa != nil && pb != nil && pa.Equal(pb)
}

func (s *Service) onGrant(l lease.Lease) {
	s.Log.Info("lease granted", "lease", l.ID, "user", l.User, "device", l.Device, "client", l.ClientIP)
	s.Metrics.leasesGranted.Inc(l.Device)
	s.Metrics.queueWait.Observe(l.Granted.Sub(l.Queued).Seconds(), l.Device)
}

// Run starts every device, the forwarders and the lease sweeper, then
// serves the API until ctx is done.
func (s *Service) Run(ctx context.Context) error {
	unlock, err := emulator.LockStateDir(s.Cfg.StateDir)
	if err != nil {
		return err
	}
	defer unlock()
	s.ctx = ctx
	var wg sync.WaitGroup
	for _, name := range s.Cfg.Names() {
		d := s.devs[name]
		if d.fwd != nil {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := d.fwd.Serve(ctx); err != nil {
					s.Log.Error("forwarder", "device", name, "listen", d.fwd.Listen, "err", err)
				}
			}()
		}
		d.ctl.Lock()
		s.start(d)
		d.ctl.Unlock()
	}
	if every := s.Cfg.HealthEvery(); every > 0 {
		go s.healthLoop(ctx, every)
	}
	go func() {
		t := time.NewTicker(5 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				s.Leases.Sweep()
			}
		}
	}()
	err = s.serveAPI(ctx)
	for _, d := range s.devs {
		d.ctl.Lock()
		s.halt(d)
		d.ctl.Unlock()
	}
	wg.Wait()
	return err
}

func (s *Service) set(d *device, f func(*DeviceStatus)) {
	d.mu.Lock()
	f(&d.st)
	d.mu.Unlock()
}

// start launches the device supervisor. Caller holds d.ctl.
func (s *Service) start(d *device) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.stop != nil {
		return
	}
	ctx, cancel := context.WithCancel(s.baseCtx())
	d.stop, d.done = cancel, make(chan struct{})
	go func() {
		defer close(d.done)
		s.supervise(ctx, d)
	}()
}

// halt stops the supervisor and waits for the emulator to exit. Caller holds d.ctl.
func (s *Service) halt(d *device) {
	d.mu.Lock()
	cancel, done := d.stop, d.done
	d.stop = nil
	d.mu.Unlock()
	if cancel != nil {
		cancel()
		<-done
	}
	s.Leases.SetBusy(d.name, true)
	s.set(d, func(st *DeviceStatus) { st.State, st.Since = "stopped", time.Now() })
}

// reset restarts the emulator, wiping user data when wipe is set. The device
// takes no new leases until it boots again.
func (s *Service) reset(d *device, wipe bool) {
	// Not ready from this moment: a client polling right after asking for a
	// reset must not see the old boot as ready while it is being stopped.
	s.Leases.SetBusy(d.name, true)
	s.set(d, func(st *DeviceStatus) { st.State, st.Since = "resetting", time.Now() })
	d.ctl.Lock()
	defer d.ctl.Unlock()
	s.halt(d)
	d.mu.Lock()
	d.wipe = wipe
	d.mu.Unlock()
	s.set(d, func(st *DeviceStatus) {
		st.State = "resetting"
		if wipe {
			st.APK = ""
		}
	})
	s.start(d)
}

func (s *Service) supervise(ctx context.Context, d *device) {
	log := s.Log.With("device", d.name)
	backoff := 5 * time.Second
	for ctx.Err() == nil {
		started := time.Now()
		err := s.runOnce(ctx, d, log)
		s.Leases.SetBusy(d.name, true)
		if ctx.Err() != nil {
			return
		}
		log.Warn("emulator exited", "err", err)
		s.Metrics.exits.Inc(d.name)
		s.set(d, func(st *DeviceStatus) {
			st.State, st.Since, st.Restarts = "crashed", time.Now(), st.Restarts+1
			if err != nil {
				st.LastErr = err.Error()
			}
		})
		if time.Since(started) > 5*time.Minute {
			backoff = 5 * time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 5*time.Minute)
	}
}

func (s *Service) runOnce(ctx context.Context, d *device, log *slog.Logger) error {
	if n, err := d.emu.ReapStale(ctx); err != nil {
		return err
	} else if n > 0 {
		s.Metrics.reaped.Add(float64(n), d.name)
		log.Warn("stopped devices left running by an earlier emuctl", "count", n)
	}
	if err := d.emu.Create(ctx); err != nil {
		return err
	}
	d.mu.Lock()
	wipe := d.wipe
	d.wipe = false
	d.mu.Unlock()
	inst, err := d.emu.Start(ctx, wipe)
	if err != nil {
		return err
	}
	log.Info("device started", "platform", d.emu.Platform(), "pid", inst.PID(), "serial", d.emu.Serial())
	started := time.Now()
	s.set(d, func(st *DeviceStatus) {
		if st.State != "resetting" {
			st.State = "starting"
		}
		st.Serial = d.emu.Serial()
		st.Since, st.LastErr = time.Now(), ""
	})
	exited := make(chan error, 1)
	go func() { exited <- inst.Wait() }()
	bootCtx, cancel := context.WithTimeout(ctx, s.Cfg.BootTimeoutDuration())
	defer cancel()
	booted := make(chan error, 1)
	go func() { booted <- d.emu.WaitBooted(bootCtx) }()
	for {
		select {
		case err := <-exited:
			return err
		case err := <-booted:
			booted = nil
			if err != nil {
				log.Error("boot timeout, killing", "err", err)
				s.Metrics.boots.Inc(d.name, "timeout")
				inst.Kill()
				continue
			}
			log.Info("booted")
			s.Metrics.boots.Inc(d.name, "ok")
			s.Metrics.bootDuration.Observe(time.Since(started).Seconds(), d.name)
			s.prepare(ctx, d, log)
			s.set(d, func(st *DeviceStatus) { st.State, st.Since, st.Checked = "booted", time.Now(), time.Now() })
			s.Leases.SetBusy(d.name, false)
		}
	}
}

func (s *Service) Devices() []DeviceStatus {
	out := []DeviceStatus{}
	for _, name := range s.Cfg.Names() {
		d := s.devs[name]
		d.mu.Lock()
		st := d.st
		d.mu.Unlock()
		if l, ok := s.Leases.Holder(name); ok {
			st.Holder = &l
		}
		out = append(out, st)
	}
	return out
}
