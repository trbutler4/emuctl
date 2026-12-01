package service

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/trbutler4/emuctl/pkg/lease"
	"github.com/trbutler4/emuctl/pkg/maestro"
)

// maestroBin finds the Maestro CLI: maestro_path, PATH, or the installer's
// default location.
func (s *Service) maestroBin() (string, error) { return s.Cfg.MaestroBin() }

// keepAlive renews lease id every 20s until the returned func is called.
func (s *Service) keepAlive(id string) func() {
	done := make(chan struct{})
	go func() {
		t := time.NewTicker(20 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				if _, err := s.Leases.Renew(id); err != nil {
					return
				}
			}
		}
	}()
	return func() { close(done) }
}

// runMaestro handles POST /v1/leases/{id}/maestro: multipart with a
// "request" JSON field (maestro.Request) and a "flows" .tar.gz. One run at a
// time per device; the run holds the lease's device, not a new lease.
func (s *Service) runMaestro(w http.ResponseWriter, r *http.Request, l lease.Lease) (any, error) {
	bin := "maestro"
	if s.maestroFn == nil {
		var err error
		if bin, err = s.maestroBin(); err != nil {
			return nil, fail(http.StatusNotImplemented, "%v", err)
		}
	}
	d := s.devs[l.Device]
	if !d.maestroMu.TryLock() {
		return nil, fail(http.StatusConflict, "a maestro run is already in progress on %s", l.Device)
	}
	defer d.maestroMu.Unlock()

	r.Body = http.MaxBytesReader(w, r.Body, maestro.MaxUpload+1<<20)
	mr, err := r.MultipartReader()
	if err != nil {
		return nil, fail(http.StatusBadRequest, "body must be multipart/form-data with \"request\" and \"flows\" parts")
	}
	var req maestro.Request
	var res maestro.Result
	ran := false
	for {
		part, err := mr.NextPart()
		if err != nil {
			break
		}
		switch part.FormName() {
		case "request":
			if err := json.NewDecoder(part).Decode(&req); err != nil {
				return nil, fail(http.StatusBadRequest, "request: %v", err)
			}
		case "flows":
			if err := os.MkdirAll(s.Cfg.DeviceDir(l.Device), 0o700); err != nil {
				return nil, err
			}
			work, err := os.MkdirTemp(s.Cfg.DeviceDir(l.Device), "maestro-")
			if err != nil {
				return nil, err
			}
			defer os.RemoveAll(work)
			if s.maestroFn == nil {
				if err := d.emu.Connect(r.Context()); err != nil {
					return nil, fail(http.StatusServiceUnavailable, "device not reachable: %v", err)
				}
			}
			id, env := d.emu.MaestroTarget()
			runner := &maestro.Runner{Bin: bin, Env: env}
			// The run is activity on the lease: keep it alive while it
			// lasts, so a long run never expires mid-flow.
			stopKeep := s.keepAlive(l.ID)
			if s.maestroFn != nil {
				res, err = s.maestroFn(r.Context(), work, id, part, req)
			} else {
				res, err = runner.Run(r.Context(), work, id, part, req, nil)
			}
			stopKeep()
			s.Log.Info("maestro", "lease", l.ID, "user", l.User, "device", l.Device,
				"flows", strings.Join(req.Flows, ","), "exit", res.ExitCode, "timed_out", res.TimedOut,
				"seconds", int(res.Seconds), "err", err)
			if err != nil {
				return nil, fail(http.StatusBadRequest, "maestro: %v", err)
			}
			result := "passed"
			if !res.Passed {
				result = "failed"
			}
			s.Metrics.maestroRuns.Inc(l.Device, result)
			ran = true
		}
		part.Close()
	}
	if !ran {
		return nil, fail(http.StatusBadRequest, "missing \"flows\" part (a .tar.gz of Maestro flows); send \"request\" before it")
	}
	return res, nil
}
