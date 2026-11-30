// Package simulator runs iOS Simulators with `xcrun simctl`. It implements
// device.Backend so the service leases simulators exactly like Android
// emulators. It needs a macOS host with Xcode and a logged-in GUI session.
package simulator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/trbutler4/emuctl/pkg/config"
	"github.com/trbutler4/emuctl/pkg/device"
)

var _ device.Backend = (*Simulator)(nil)

type Simulator struct {
	Cfg  *config.Config
	Name string
	Dev  config.Device

	mu   sync.Mutex
	udid string

	// run executes `xcrun simctl ARGS`. Tests replace it.
	run func(ctx context.Context, args ...string) ([]byte, error)
}

func New(c *config.Config, name string) (*Simulator, error) {
	d, ok := c.Devices[name]
	if !ok {
		return nil, fmt.Errorf("unknown device %q (have %v)", name, c.Names())
	}
	return &Simulator{Cfg: c, Name: name, Dev: d}, nil
}

func (s *Simulator) Platform() string { return device.IOS }

// SimName is the simctl device name emuctl owns.
func (s *Simulator) SimName() string { return s.Cfg.SimName(s.Name) }

// Serial is the simulator UDID, empty until Create has run.
func (s *Simulator) Serial() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.udid
}

func (s *Simulator) simctl(ctx context.Context, args ...string) ([]byte, error) {
	if s.run != nil {
		return s.run(ctx, args...)
	}
	cmd := exec.CommandContext(ctx, "xcrun", append([]string{"simctl"}, args...)...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return out, fmt.Errorf("simctl %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

// simDevice is one entry of `simctl list -j devices`.
type simDevice struct {
	UDID        string `json:"udid"`
	Name        string `json:"name"`
	State       string `json:"state"`
	IsAvailable bool   `json:"isAvailable"`
	DeviceType  string `json:"deviceTypeIdentifier"`
	Runtime     string `json:"-"`
}

// devices lists every simulator, with its runtime filled in.
func (s *Simulator) devices(ctx context.Context) ([]simDevice, error) {
	out, err := s.simctl(ctx, "list", "-j", "devices")
	if err != nil {
		return nil, err
	}
	var v struct {
		Devices map[string][]simDevice `json:"devices"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return nil, fmt.Errorf("parse simctl devices: %w", err)
	}
	var all []simDevice
	for rt, list := range v.Devices {
		for _, d := range list {
			d.Runtime = rt
			all = append(all, d)
		}
	}
	return all, nil
}

// find returns this device's simulator, matched by UDID once known, else by name.
func (s *Simulator) find(ctx context.Context) (simDevice, bool, error) {
	list, err := s.devices(ctx)
	if err != nil {
		return simDevice{}, false, err
	}
	udid := s.Serial()
	for _, d := range list {
		if (udid != "" && d.UDID == udid) || (udid == "" && d.Name == s.SimName() && d.IsAvailable) {
			return d, true, nil
		}
	}
	return simDevice{}, false, nil
}

type runtime struct {
	Identifier  string `json:"identifier"`
	Name        string `json:"name"`
	Version     string `json:"version"`
	Platform    string `json:"platform"`
	IsAvailable bool   `json:"isAvailable"`
	DeviceTypes []struct {
		Identifier string `json:"identifier"`
		Name       string `json:"name"`
		Family     string `json:"productFamily"`
	} `json:"supportedDeviceTypes"`
}

func (s *Simulator) runtimes(ctx context.Context) ([]runtime, error) {
	out, err := s.simctl(ctx, "list", "-j", "runtimes")
	if err != nil {
		return nil, err
	}
	var v struct {
		Runtimes []runtime `json:"runtimes"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return nil, fmt.Errorf("parse simctl runtimes: %w", err)
	}
	return v.Runtimes, nil
}

// versionLess compares dotted versions numerically.
func versionLess(a, b string) bool {
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < max(len(pa), len(pb)); i++ {
		var x, y int
		if i < len(pa) {
			x, _ = strconv.Atoi(pa[i])
		}
		if i < len(pb) {
			y, _ = strconv.Atoi(pb[i])
		}
		if x != y {
			return x < y
		}
	}
	return false
}

// resolve picks the runtime and device type to create the simulator with.
func resolve(rts []runtime, wantRuntime, wantType string) (rtID, typeID string, err error) {
	var ios []runtime
	for _, r := range rts {
		if r.IsAvailable && (r.Platform == "" || r.Platform == "iOS") && strings.Contains(r.Identifier, ".iOS-") {
			ios = append(ios, r)
		}
	}
	if len(ios) == 0 {
		return "", "", errors.New("no iOS simulator runtime installed: run `xcodebuild -downloadPlatform iOS`")
	}
	sort.Slice(ios, func(i, j int) bool { return versionLess(ios[j].Version, ios[i].Version) })
	rt := ios[0]
	if wantRuntime != "" {
		found := false
		for _, r := range ios {
			if r.Identifier == wantRuntime || r.Name == wantRuntime || r.Version == wantRuntime || "iOS "+r.Version == wantRuntime {
				rt, found = r, true
				break
			}
		}
		if !found {
			return "", "", fmt.Errorf("runtime %q is not installed (have %s)", wantRuntime, names(ios))
		}
	}
	if wantType != "" {
		for _, t := range rt.DeviceTypes {
			if t.Identifier == wantType || t.Name == wantType {
				return rt.Identifier, t.Identifier, nil
			}
		}
		return "", "", fmt.Errorf("device type %q is not supported by %s", wantType, rt.Name)
	}
	// Default: the newest iPhone Pro, by model number ("iPhone 17 Pro").
	// List order differs between Xcode versions, so it is not relied on.
	best, bestN := "", -1
	for _, t := range rt.DeviceTypes {
		if t.Family != "iPhone" || !strings.HasSuffix(t.Name, " Pro") {
			continue
		}
		var n int
		if _, err := fmt.Sscanf(t.Name, "iPhone %d Pro", &n); err == nil && n > bestN {
			best, bestN = t.Identifier, n
		}
	}
	if best != "" {
		return rt.Identifier, best, nil
	}
	for _, t := range rt.DeviceTypes {
		if t.Family == "iPhone" {
			return rt.Identifier, t.Identifier, nil
		}
	}
	return "", "", fmt.Errorf("%s supports no iPhone device type", rt.Name)
}

func names(rts []runtime) string {
	var n []string
	for _, r := range rts {
		n = append(n, r.Name)
	}
	return strings.Join(n, ", ")
}

// Plan reports which runtime and device type Create would use (or uses, if
// the simulator already exists) and its UDID if it exists. For `doctor`.
func (s *Simulator) Plan(ctx context.Context) (runtimeID, typeID, udid string, err error) {
	if d, ok, err := s.find(ctx); err != nil {
		return "", "", "", err
	} else if ok {
		return d.Runtime, d.DeviceType, d.UDID, nil
	}
	rts, err := s.runtimes(ctx)
	if err != nil {
		return "", "", "", err
	}
	rt, typ, err := resolve(rts, s.Dev.Runtime, s.Dev.DeviceType)
	return rt, typ, "", err
}

// Create makes the simulator if it does not exist yet. It never replaces one.
func (s *Simulator) Create(ctx context.Context) error {
	d, ok, err := s.find(ctx)
	if err != nil {
		return err
	}
	if ok {
		s.setUDID(d.UDID)
		return nil
	}
	rts, err := s.runtimes(ctx)
	if err != nil {
		return err
	}
	rt, typ, err := resolve(rts, s.Dev.Runtime, s.Dev.DeviceType)
	if err != nil {
		return fmt.Errorf("%s: %w", s.Name, err)
	}
	out, err := s.simctl(ctx, "create", s.SimName(), typ, rt)
	if err != nil {
		return err
	}
	s.setUDID(strings.TrimSpace(string(out)))
	return nil
}

func (s *Simulator) setUDID(u string) {
	s.mu.Lock()
	s.udid = u
	s.mu.Unlock()
}

func (s *Simulator) state(ctx context.Context) (string, error) {
	d, ok, err := s.find(ctx)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", nil
	}
	return d.State, nil
}

// ReapStale shuts down this device's simulator if an earlier emuctl left it
// running, so every supervised boot starts from Shutdown.
func (s *Simulator) ReapStale(ctx context.Context) (int, error) {
	st, err := s.state(ctx)
	if err != nil || st == "" || st == "Shutdown" {
		return 0, err
	}
	if _, err := s.simctl(ctx, "shutdown", s.Serial()); err != nil {
		return 0, err
	}
	return 1, nil
}

// instance is one boot of the simulator. CoreSimulator owns the process, so
// Wait polls the device state until it leaves Booted.
type instance struct {
	s      *Simulator
	cancel context.CancelFunc
	done   chan struct{}
	err    error
}

func (i *instance) Wait() error { <-i.done; return i.err }
func (i *instance) PID() int    { return 0 }
func (i *instance) Kill()       { i.cancel() }

// Start boots the simulator, erasing it first when wipe is set.
func (s *Simulator) Start(ctx context.Context, wipe bool) (device.Instance, error) {
	if err := os.MkdirAll(s.Cfg.DeviceDir(s.Name), 0o700); err != nil {
		return nil, err
	}
	logf, err := os.OpenFile(s.Cfg.LogPath(s.Name), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, err
	}
	logLine := func(f string, a ...any) {
		fmt.Fprintf(logf, "%s %s\n", time.Now().Format(time.RFC3339), fmt.Sprintf(f, a...))
	}
	udid := s.Serial()
	if udid == "" {
		logf.Close()
		return nil, errors.New("simulator not created")
	}
	if wipe {
		logLine("erase %s", udid)
		if out, err := s.simctl(ctx, "erase", udid); err != nil {
			logLine("erase failed: %v %s", err, out)
			logf.Close()
			return nil, err
		}
	}
	logLine("boot %s (%s)", udid, s.SimName())
	if out, err := s.simctl(ctx, "boot", udid); err != nil && !strings.Contains(err.Error(), "current state: Booted") {
		logLine("boot failed: %v %s", err, out)
		logf.Close()
		return nil, err
	}
	if s.Dev.Window {
		s.openWindow(ctx, udid, logLine)
	}
	ictx, cancel := context.WithCancel(ctx)
	in := &instance{s: s, cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(in.done)
		defer logf.Close()
		in.err = s.watch(ictx, logLine)
		// Stopped by emuctl (halt, reset or Kill): shut the simulator down
		// so the next boot starts clean, like the emulator process exiting.
		sctx, scancel := context.WithTimeout(context.Background(), time.Minute)
		defer scancel()
		if st, _ := s.state(sctx); st == "Booted" || st == "Booting" {
			logLine("shutdown %s", udid)
			s.simctl(sctx, "shutdown", udid)
		}
	}()
	return in, nil
}

// watch returns when the simulator stops being booted, or nil when ctx ends.
func (s *Simulator) watch(ctx context.Context, logLine func(string, ...any)) error {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	misses := 0
	seenBooted := false
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
		qctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		st, err := s.state(qctx)
		cancel()
		switch {
		case ctx.Err() != nil:
			return nil
		case err != nil:
			// simctl being slow is not evidence the simulator stopped.
			continue
		case st == "Booted":
			seenBooted, misses = true, 0
		case st == "Booting" && !seenBooted:
		case st == "":
			logLine("simulator %s disappeared", s.Serial())
			return errors.New("simulator was deleted")
		default:
			// One odd reading can be a transition; two in a row is a stop.
			if misses++; misses >= 2 {
				logLine("simulator state %s", st)
				return fmt.Errorf("simulator %s", strings.ToLower(st))
			}
		}
	}
}

func (s *Simulator) openWindow(ctx context.Context, udid string, logLine func(string, ...any)) {
	dev, err := exec.CommandContext(ctx, "xcode-select", "-p").Output()
	if err != nil {
		logLine("open Simulator.app: %v", err)
		return
	}
	app := filepath.Join(strings.TrimSpace(string(dev)), "Applications", "Simulator.app")
	if out, err := exec.CommandContext(ctx, "open", "-g", app, "--args", "-CurrentDeviceUDID", udid).CombinedOutput(); err != nil {
		logLine("open Simulator.app: %v %s", err, out)
	}
}

// WaitBooted blocks until the simulator has finished booting.
func (s *Simulator) WaitBooted(ctx context.Context) error {
	if _, err := s.simctl(ctx, "bootstatus", s.Serial()); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("%s: boot not complete: %w", s.Name, ctx.Err())
		}
		return err
	}
	return nil
}

// Connect checks the simulator is booted. simctl needs no connection.
func (s *Simulator) Connect(ctx context.Context) error {
	st, err := s.state(ctx)
	if err != nil {
		return err
	}
	if st != "Booted" {
		return fmt.Errorf("simulator is %q, not booted", st)
	}
	return nil
}

// Check reports Healthy when CoreSimulator says the device is booted.
func (s *Simulator) Check(ctx context.Context) (device.Health, error) {
	st, err := s.state(ctx)
	switch {
	case ctx.Err() != nil:
		return device.Unknown, fmt.Errorf("check timed out: %w", ctx.Err())
	case err != nil:
		return device.Unknown, err
	case st == "Booted":
		return device.Healthy, nil
	case st == "":
		return device.Broken, errors.New("simulator no longer exists")
	default:
		return device.Broken, fmt.Errorf("simulator state %s", st)
	}
}

// Screenshot returns a PNG of the simulator screen. simctl renders it from
// the host side, so it also shows system prompts.
func (s *Simulator) Screenshot(ctx context.Context) ([]byte, error) {
	f, err := os.CreateTemp("", "emuctl-sim-*.png")
	if err != nil {
		return nil, err
	}
	path := f.Name()
	f.Close()
	defer os.Remove(path)
	if _, err := s.simctl(ctx, "io", s.Serial(), "screenshot", "--type=png", path); err != nil {
		return nil, err
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(string(b), "\x89PNG") {
		return nil, fmt.Errorf("not a PNG: %d bytes", len(b))
	}
	return b, nil
}

// HostScreenshot is Screenshot: simctl always captures from the host.
func (s *Simulator) HostScreenshot(ctx context.Context) ([]byte, error) { return s.Screenshot(ctx) }

// MaestroTarget is the simulator UDID.
func (s *Simulator) MaestroTarget() (string, []string) { return s.Serial(), nil }

// Biometric notifications understood by the simulator's BiometricKit.
const (
	notifyEnrolled = "com.apple.BiometricKit.enrollmentChanged"
	notifyFaceOK   = "com.apple.BiometricKit_Sim.pearl.match"
	notifyFaceBad  = "com.apple.BiometricKit_Sim.pearl.nomatch"
	notifyTouchOK  = "com.apple.BiometricKit_Sim.fingerTouch.match"
)

func (s *Simulator) notify(ctx context.Context, args ...string) ([]byte, error) {
	return s.simctl(ctx, append([]string{"spawn", s.Serial(), "notifyutil"}, args...)...)
}

// enrolled reports whether Face ID / Touch ID is enrolled.
func (s *Simulator) enrolled(ctx context.Context) bool {
	out, err := s.notify(ctx, "-g", notifyEnrolled)
	f := strings.Fields(string(out))
	return err == nil && len(f) == 2 && f[1] == "1"
}

// EnsureFingerprint enrolls Face ID (or Touch ID on devices with a home
// button), so apps that lock with biometrics can be unlocked with FingerTouch.
func (s *Simulator) EnsureFingerprint(ctx context.Context) error {
	if s.enrolled(ctx) {
		return nil
	}
	if out, err := s.notify(ctx, "-s", notifyEnrolled, "1"); err != nil {
		return fmt.Errorf("enroll: %v %s", err, out)
	}
	if out, err := s.notify(ctx, "-p", notifyEnrolled); err != nil {
		return fmt.Errorf("enroll: %v %s", err, out)
	}
	if !s.enrolled(ctx) {
		return errors.New("enrollment did not stick")
	}
	return nil
}

// FingerTouch presents a matching face and finger. id 1 matches; any other
// id presents a non-matching face, to test the failure path.
func (s *Simulator) FingerTouch(ctx context.Context, id int) error {
	if id != 1 {
		_, err := s.notify(ctx, "-p", notifyFaceBad)
		return err
	}
	if _, err := s.notify(ctx, "-p", notifyFaceOK); err != nil {
		return err
	}
	_, err := s.notify(ctx, "-p", notifyTouchOK)
	return err
}

// UnlockScreen answers a biometric prompt with a match. A simulator has no
// lock screen, and simctl cannot see what is on screen, so the result never
// claims the prompt cleared: check with a screenshot.
func (s *Simulator) UnlockScreen(ctx context.Context) device.UnlockResult {
	r := device.UnlockResult{Found: []string{"unknown"}}
	if !s.enrolled(ctx) {
		r.Error = "no biometrics enrolled (set \"fingerprint\": true on the device), and the simulator has no lock screen to dismiss"
		return r
	}
	if err := s.FingerTouch(ctx, 1); err != nil {
		r.Error = err.Error()
		return r
	}
	r.Actions = []string{"biometric-match"}
	r.Error = "sent a matching face/finger; simctl cannot read the screen, so take a screenshot to confirm"
	return r
}

// KeepAwake is a no-op: simulators never sleep or lock.
func (s *Simulator) KeepAwake(ctx context.Context) error { return nil }

// EnsurePIN is a no-op: simulators have no passcode.
func (s *Simulator) EnsurePIN(ctx context.Context) error { return nil }

// DisableAnimations turns on Reduce Motion, the closest iOS has to
// Android's animation scales. Apps read it at launch.
func (s *Simulator) DisableAnimations(ctx context.Context) error {
	if out, err := s.simctl(ctx, "spawn", s.Serial(), "defaults", "write", "com.apple.Accessibility", "ReduceMotionEnabled", "-bool", "true"); err != nil {
		return fmt.Errorf("reduce motion: %v %s", err, out)
	}
	return nil
}

// ClearPackages resets each installed app to a fresh state without
// uninstalling it: terminate, empty its data container and reset its
// privacy grants. The keychain is shared by all apps on a simulator, so it
// is reset once when any app was cleared.
func (s *Simulator) ClearPackages(ctx context.Context, bundles []string) error {
	udid := s.Serial()
	cleared := false
	for _, b := range bundles {
		out, err := s.simctl(ctx, "get_app_container", udid, b, "data")
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			continue // not installed
		}
		dir := strings.TrimSpace(string(out))
		if !strings.Contains(dir, "/CoreSimulator/Devices/"+udid+"/") {
			return fmt.Errorf("%s: unexpected data container %q", b, dir)
		}
		s.simctl(ctx, "terminate", udid, b)
		if err := emptyDir(dir); err != nil {
			return fmt.Errorf("clear %s: %w", b, err)
		}
		// Recreate the standard layout apps expect.
		for _, sub := range []string{"Documents", "Library/Caches", "Library/Preferences", "tmp"} {
			os.MkdirAll(filepath.Join(dir, sub), 0o755)
		}
		if out, err := s.simctl(ctx, "privacy", udid, "reset", "all", b); err != nil {
			return fmt.Errorf("privacy reset %s: %v %s", b, err, out)
		}
		cleared = true
	}
	if cleared {
		if out, err := s.simctl(ctx, "keychain", udid, "reset"); err != nil {
			return fmt.Errorf("keychain reset: %v %s", err, out)
		}
	}
	return nil
}

func emptyDir(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
			return err
		}
	}
	return nil
}

// shellAllowed are the simctl subcommands a lease holder may run. Each takes
// the device as its first argument, which emuctl fills in, so a holder can
// only touch their own simulator. A simulator shares the host's filesystem
// and user, so subcommands that run host binaries or read host paths (spawn,
// install, addmedia, keychain, io) are left out: use the install and
// screenshot endpoints instead.
var shellAllowed = map[string]bool{
	"appinfo": true, "getenv": true, "launch": true, "listapps": true,
	"location": true, "openurl": true, "pbpaste": true, "privacy": true,
	"status_bar": true, "terminate": true, "ui": true, "uninstall": true,
}

// Shell runs `xcrun simctl SUBCOMMAND <udid> ARGS...` for an allowed
// subcommand. A simulator has no shell of its own, so the command is a simctl
// subcommand line, e.g. "launch com.example.app" or "openurl myapp://home".
func (s *Simulator) Shell(ctx context.Context, command string) ([]byte, int, error) {
	args, err := splitArgs(command)
	if err != nil {
		return []byte(err.Error() + "\n"), 2, nil
	}
	if len(args) == 0 || !shellAllowed[args[0]] {
		allowed := make([]string, 0, len(shellAllowed))
		for k := range shellAllowed {
			allowed = append(allowed, k)
		}
		sort.Strings(allowed)
		return []byte("iOS shell runs simctl subcommands on your simulator: " + strings.Join(allowed, ", ") + "\n"), 2, nil
	}
	full := append([]string{"simctl", args[0], s.Serial()}, args[1:]...)
	if s.run != nil {
		out, err := s.run(ctx, full[1:]...)
		if err != nil {
			return append(out, []byte(err.Error())...), 1, nil
		}
		return out, 0, nil
	}
	cmd := exec.CommandContext(ctx, "xcrun", full...)
	out, err := cmd.CombinedOutput()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return out, ee.ExitCode(), nil
	}
	return out, 0, err
}

// splitArgs splits a command line on spaces, honouring single and double
// quotes and backslash escapes. It never invokes a shell.
func splitArgs(s string) ([]string, error) {
	var args []string
	var cur strings.Builder
	in, quote, esc := false, rune(0), false
	for _, r := range s {
		switch {
		case esc:
			cur.WriteRune(r)
			esc, in = false, true
		case r == '\\' && quote != '\'':
			esc = true
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
		case r == '\'' || r == '"':
			quote, in = r, true
		case r == ' ' || r == '\t' || r == '\n':
			if in {
				args = append(args, cur.String())
				cur.Reset()
				in = false
			}
		default:
			cur.WriteRune(r)
			in = true
		}
	}
	if quote != 0 || esc {
		return nil, errors.New("unterminated quote or escape")
	}
	if in {
		args = append(args, cur.String())
	}
	return args, nil
}

// Install unpacks an archive (.tar.gz, .tar or .zip) holding one simulator
// .app at its top level and installs it.
func (s *Simulator) Install(ctx context.Context, path string) (string, error) {
	dir, err := os.MkdirTemp(filepath.Dir(path), "unpack-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	// bsdtar reads tar, gzip and zip alike.
	if out, err := exec.CommandContext(ctx, "tar", "-xf", path, "-C", dir).CombinedOutput(); err != nil {
		return "", fmt.Errorf("unpack: upload a .tar.gz or .zip of a simulator .app: %v %s", err, strings.TrimSpace(string(out)))
	}
	app, err := findApp(dir)
	if err != nil {
		return "", err
	}
	if _, err := s.simctl(ctx, "install", s.Serial(), app); err != nil {
		return "", err
	}
	id := bundleID(ctx, app)
	return strings.TrimSpace("installed " + filepath.Base(app) + " " + id), nil
}

// findApp returns the single .app bundle at the top of dir (or one level
// down, for archives of a build products folder).
func findApp(dir string) (string, error) {
	for _, pat := range []string{"*.app", "*/*.app"} {
		m, _ := filepath.Glob(filepath.Join(dir, pat))
		var apps []string
		for _, p := range m {
			if st, err := os.Stat(p); err == nil && st.IsDir() {
				apps = append(apps, p)
			}
		}
		switch len(apps) {
		case 0:
			continue
		case 1:
			return apps[0], nil
		default:
			return "", fmt.Errorf("archive holds %d .app bundles, want one", len(apps))
		}
	}
	return "", errors.New("archive holds no .app bundle (build for the iphonesimulator SDK and archive the .app)")
}

func bundleID(ctx context.Context, app string) string {
	out, err := exec.CommandContext(ctx, "plutil", "-extract", "CFBundleIdentifier", "raw", "-o", "-", filepath.Join(app, "Info.plist")).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}
