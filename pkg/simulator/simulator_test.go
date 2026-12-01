package simulator

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/trbutler4/emuctl/pkg/config"
	"github.com/trbutler4/emuctl/pkg/device"
)

const runtimesJSON = `{"runtimes":[
 {"identifier":"com.apple.CoreSimulator.SimRuntime.iOS-18-2","name":"iOS 18.2","version":"18.2","platform":"iOS","isAvailable":true,
  "supportedDeviceTypes":[{"identifier":"com.apple.CoreSimulator.SimDeviceType.iPhone-16-Pro","name":"iPhone 16 Pro","productFamily":"iPhone"}]},
 {"identifier":"com.apple.CoreSimulator.SimRuntime.iOS-26-5","name":"iOS 26.5","version":"26.5","platform":"iOS","isAvailable":true,
  "supportedDeviceTypes":[
   {"identifier":"com.apple.CoreSimulator.SimDeviceType.iPhone-17-Pro","name":"iPhone 17 Pro","productFamily":"iPhone"},
   {"identifier":"com.apple.CoreSimulator.SimDeviceType.iPhone-17-Pro-Max","name":"iPhone 17 Pro Max","productFamily":"iPhone"},
   {"identifier":"com.apple.CoreSimulator.SimDeviceType.iPhone-16-Pro","name":"iPhone 16 Pro","productFamily":"iPhone"},
   {"identifier":"com.apple.CoreSimulator.SimDeviceType.iPhone-11-Pro","name":"iPhone 11 Pro","productFamily":"iPhone"},
   {"identifier":"com.apple.CoreSimulator.SimDeviceType.iPad-Pro-13","name":"iPad Pro 13-inch","productFamily":"iPad"}]},
 {"identifier":"com.apple.CoreSimulator.SimRuntime.watchOS-26-0","name":"watchOS 26.0","version":"26.0","platform":"watchOS","isAvailable":true,"supportedDeviceTypes":[]}
]}`

func TestResolveDefaults(t *testing.T) {
	s := &Simulator{run: fixed(map[string]string{"list -j runtimes": runtimesJSON})}
	rts, err := s.runtimes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	rt, typ, err := resolve(rts, "", "")
	if err != nil {
		t.Fatal(err)
	}
	// Newest iOS (26.5 beats 18.2 numerically) and its newest Pro by model
	// number, whatever the list order (Xcode lists newest first; 11 last).
	if rt != "com.apple.CoreSimulator.SimRuntime.iOS-26-5" || typ != "com.apple.CoreSimulator.SimDeviceType.iPhone-17-Pro" {
		t.Fatalf("got %s %s", rt, typ)
	}
	for _, c := range []struct{ rt, typ, wantRT, wantType string }{
		{"iOS 18.2", "", "com.apple.CoreSimulator.SimRuntime.iOS-18-2", "com.apple.CoreSimulator.SimDeviceType.iPhone-16-Pro"},
		{"18.2", "iPhone 16 Pro", "com.apple.CoreSimulator.SimRuntime.iOS-18-2", "com.apple.CoreSimulator.SimDeviceType.iPhone-16-Pro"},
		{"", "iPhone 17 Pro Max", "com.apple.CoreSimulator.SimRuntime.iOS-26-5", "com.apple.CoreSimulator.SimDeviceType.iPhone-17-Pro-Max"},
		{"com.apple.CoreSimulator.SimRuntime.iOS-26-5", "com.apple.CoreSimulator.SimDeviceType.iPad-Pro-13", "com.apple.CoreSimulator.SimRuntime.iOS-26-5", "com.apple.CoreSimulator.SimDeviceType.iPad-Pro-13"},
	} {
		rt, typ, err := resolve(rts, c.rt, c.typ)
		if err != nil || rt != c.wantRT || typ != c.wantType {
			t.Errorf("resolve(%q, %q) = %s %s %v", c.rt, c.typ, rt, typ, err)
		}
	}
	if _, _, err := resolve(rts, "iOS 9.0", ""); err == nil || !strings.Contains(err.Error(), "not installed") {
		t.Errorf("missing runtime: %v", err)
	}
	if _, _, err := resolve(rts, "iOS 18.2", "iPhone 17 Pro"); err == nil {
		t.Error("device type unsupported by runtime must fail")
	}
	if _, _, err := resolve(nil, "", ""); err == nil || !strings.Contains(err.Error(), "downloadPlatform") {
		t.Errorf("no runtimes: %v", err)
	}
}

func TestVersionLess(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{{"9.3", "18.2", true}, {"26.5", "26.10", true}, {"26.5", "26.5", false}, {"27", "26.5", false}} {
		if got := versionLess(c.a, c.b); got != c.want {
			t.Errorf("versionLess(%s, %s) = %v", c.a, c.b, got)
		}
	}
}

// fake simctl: replies by joined args prefix, records calls.
type fake struct {
	mu      sync.Mutex
	calls   []string
	replies map[string]string
	fail    map[string]bool
}

func (f *fake) run(ctx context.Context, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	line := strings.Join(args, " ")
	f.calls = append(f.calls, line)
	for k := range f.fail {
		if strings.HasPrefix(line, k) {
			return nil, errors.New("simctl failed: " + k)
		}
	}
	best := ""
	for k := range f.replies {
		if strings.HasPrefix(line, k) && len(k) > len(best) {
			best = k
		}
	}
	return []byte(f.replies[best]), nil
}

func (f *fake) got() string { f.mu.Lock(); defer f.mu.Unlock(); return strings.Join(f.calls, "\n") }

func fixed(r map[string]string) func(context.Context, ...string) ([]byte, error) {
	return (&fake{replies: r}).run
}

func devicesJSON(name, udid, state string) string {
	return `{"devices":{"com.apple.CoreSimulator.SimRuntime.iOS-26-5":[
	 {"udid":"OTHER","name":"iPhone-1","state":"Booted","isAvailable":true},
	 {"udid":"` + udid + `","name":"` + name + `","state":"` + state + `","isAvailable":true,"deviceTypeIdentifier":"com.apple.CoreSimulator.SimDeviceType.iPhone-17-Pro"}]}}`
}

func newSim(t *testing.T, f *fake, dev string) *Simulator {
	t.Helper()
	cfg, err := config.Parse([]byte(`{"state_dir":"` + t.TempDir() + `","devices":{"iphone-1":` + dev + `}}`))
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(cfg, "iphone-1")
	if err != nil {
		t.Fatal(err)
	}
	s.run = f.run
	return s
}

func TestCreateReusesOrCreates(t *testing.T) {
	ctx := context.Background()
	// Exists: adopted by name, never recreated.
	f := &fake{replies: map[string]string{"list -j devices": devicesJSON("emuctl-iphone-1", "U1", "Shutdown")}}
	s := newSim(t, f, `{"platform":"ios"}`)
	if err := s.Create(ctx); err != nil || s.Serial() != "U1" {
		t.Fatalf("adopt: %v %q", err, s.Serial())
	}
	if strings.Contains(f.got(), "create") {
		t.Fatalf("must not create when it exists:\n%s", f.got())
	}
	// Missing: created with the resolved type and runtime.
	f = &fake{replies: map[string]string{
		"list -j devices":  `{"devices":{}}`,
		"list -j runtimes": runtimesJSON,
		"create":           "NEW-UDID\n",
	}}
	s = newSim(t, f, `{"platform":"ios","device_type":"iPhone 16 Pro","runtime":"iOS 18.2"}`)
	if err := s.Create(ctx); err != nil || s.Serial() != "NEW-UDID" {
		t.Fatalf("create: %v %q", err, s.Serial())
	}
	if !strings.Contains(f.got(), "create emuctl-iphone-1 com.apple.CoreSimulator.SimDeviceType.iPhone-16-Pro com.apple.CoreSimulator.SimRuntime.iOS-18-2") {
		t.Fatalf("create args:\n%s", f.got())
	}
}

func TestCheck(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		state string
		want  device.Health
	}{{"Booted", device.Healthy}, {"Shutdown", device.Broken}, {"Shutting Down", device.Broken}} {
		f := &fake{replies: map[string]string{"list -j devices": devicesJSON("emuctl-iphone-1", "U1", c.state)}}
		s := newSim(t, f, `{"platform":"ios"}`)
		s.setUDID("U1")
		if h, _ := s.Check(ctx); h != c.want {
			t.Errorf("%s: %v, want %v", c.state, h, c.want)
		}
	}
	// Deleted under us: broken.
	f := &fake{replies: map[string]string{"list -j devices": `{"devices":{}}`}}
	s := newSim(t, f, `{"platform":"ios"}`)
	s.setUDID("U1")
	if h, _ := s.Check(ctx); h != device.Broken {
		t.Errorf("deleted: %v", h)
	}
	// simctl itself failing is not evidence the simulator is broken.
	f = &fake{fail: map[string]bool{"list": true}}
	s = newSim(t, f, `{"platform":"ios"}`)
	s.setUDID("U1")
	if h, _ := s.Check(ctx); h != device.Unknown {
		t.Errorf("simctl error: %v", h)
	}
}

func TestShellAllowlist(t *testing.T) {
	ctx := context.Background()
	f := &fake{replies: map[string]string{"launch": "com.x: 123\n"}}
	s := newSim(t, f, `{"platform":"ios"}`)
	s.setUDID("U1")
	out, code, err := s.Shell(ctx, `launch com.x --flag "a b"`)
	if err != nil || code != 0 || string(out) != "com.x: 123\n" {
		t.Fatalf("launch: %q %d %v", out, code, err)
	}
	if got := f.got(); got != "launch U1 com.x --flag a b" {
		t.Fatalf("args: %q", got)
	}
	for _, bad := range []string{"spawn U1 /bin/sh", "install /etc", "delete all", "erase", "io screenshot /tmp/x", ""} {
		_, code, err := s.Shell(ctx, bad)
		if err != nil || code != 2 {
			t.Errorf("%q: code %d err %v, want refused", bad, code, err)
		}
	}
	if _, code, _ := s.Shell(ctx, `launch "unterminated`); code != 2 {
		t.Error("bad quoting must be refused")
	}
}

func TestSplitArgs(t *testing.T) {
	got, err := splitArgs(`openurl 'oku://x?a=1&b=2' "two words" esc\ aped`)
	want := []string{"openurl", "oku://x?a=1&b=2", "two words", "esc aped"}
	if err != nil || strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("%q %v", got, err)
	}
}

func TestClearPackages(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	data := filepath.Join(tmp, "CoreSimulator", "Devices", "U1", "data", "Containers", "Data", "Application", "A")
	os.MkdirAll(filepath.Join(data, "Documents"), 0o755)
	os.WriteFile(filepath.Join(data, "Documents", "session.json"), []byte("secret"), 0o600)
	f := &fake{
		replies: map[string]string{"get_app_container U1 com.app data": data + "\n"},
		fail:    map[string]bool{"get_app_container U1 com.missing": true},
	}
	s := newSim(t, f, `{"platform":"ios"}`)
	s.setUDID("U1")
	if err := s.ClearPackages(ctx, []string{"com.missing", "com.app"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(data, "Documents", "session.json")); !os.IsNotExist(err) {
		t.Fatal("app data must be removed")
	}
	if st, err := os.Stat(filepath.Join(data, "Library", "Caches")); err != nil || !st.IsDir() {
		t.Fatal("standard container layout must be recreated")
	}
	got := f.got()
	for _, want := range []string{"terminate U1 com.app", "privacy U1 reset all com.app", "keychain U1 reset"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "terminate U1 com.missing") {
		t.Error("uninstalled app must be skipped")
	}
	// A container outside this simulator is refused, never emptied.
	f = &fake{replies: map[string]string{"get_app_container": "/Users/me/Documents\n"}}
	s = newSim(t, f, `{"platform":"ios"}`)
	s.setUDID("U1")
	if err := s.ClearPackages(ctx, []string{"com.app"}); err == nil {
		t.Fatal("unexpected container path must fail")
	}
}

func TestFindApp(t *testing.T) {
	dir := t.TempDir()
	if _, err := findApp(dir); err == nil {
		t.Fatal("empty archive must fail")
	}
	os.MkdirAll(filepath.Join(dir, "Release-iphonesimulator", "OkuDev.app"), 0o755)
	if p, err := findApp(dir); err != nil || filepath.Base(p) != "OkuDev.app" {
		t.Fatalf("nested: %q %v", p, err)
	}
	os.MkdirAll(filepath.Join(dir, "A.app"), 0o755)
	os.MkdirAll(filepath.Join(dir, "B.app"), 0o755)
	if _, err := findApp(dir); err == nil {
		t.Fatal("two apps must fail")
	}
}

func TestBiometrics(t *testing.T) {
	ctx := context.Background()
	f := &fake{replies: map[string]string{"spawn U1 notifyutil -g": "com.apple.BiometricKit.enrollmentChanged 0\n"}}
	s := newSim(t, f, `{"platform":"ios","fingerprint":false}`)
	s.setUDID("U1")
	if r := s.UnlockScreen(ctx); r.Cleared || !strings.Contains(r.Error, "no biometrics") {
		t.Fatalf("not enrolled: %+v", r)
	}
	f.replies["spawn U1 notifyutil -g"] = "com.apple.BiometricKit.enrollmentChanged 1\n"
	if err := s.EnsureFingerprint(ctx); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(f.got(), "notifyutil -s") {
		t.Fatal("already enrolled must not re-enroll")
	}
	if r := s.UnlockScreen(ctx); r.Cleared || len(r.Actions) != 1 {
		t.Fatalf("unlock must act but not claim success: %+v", r)
	}
	if !strings.Contains(f.got(), "notifyutil -p com.apple.BiometricKit_Sim.pearl.match") {
		t.Fatalf("match not sent:\n%s", f.got())
	}
}
