package config

import (
	"strings"
	"testing"
)

func TestDefaultsAndAuth(t *testing.T) {
	c, err := Parse([]byte(`{"users":{"alice":"` + HashToken("secret") + `"},"devices":{"b":{},"a":{"expose_port":15601}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if c.Devices["a"].ConsolePort != 5600 || c.Devices["b"].ConsolePort != 5602 {
		t.Fatalf("ports: %+v", c.Devices)
	}
	if u, ok := c.Authenticate("secret"); !ok || u != "alice" {
		t.Fatal("auth failed")
	}
	if _, ok := c.Authenticate("nope"); ok {
		t.Fatal("bad token accepted")
	}
	if _, ok := c.Authenticate(""); ok {
		t.Fatal("empty token accepted")
	}
}

func TestValidation(t *testing.T) {
	for _, bad := range []string{
		`{"devices":{"a":{"console_port":5601}}}`,
		`{"devices":{"a":{"console_port":5600},"b":{"console_port":5600}}}`,
		`{"devices":{"a":{"console_port":5600,"expose_port":5601}}}`,
		`{"devices":{"Bad":{}}}`,
		`{"users":{"u":"plaintext"},"devices":{}}`,
		`{"lease_ttl":"soon","devices":{}}`,
		`{"devices":{"a":{"fingerprint":true}}}`,
		`{"devices":{"a":{"unlock_pin":"12"}}}`,
		`{"devices":{"a":{"unlock_pin":"12a4"}}}`,
	} {
		if _, err := Parse([]byte(bad)); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

func TestFingerprintConfig(t *testing.T) {
	c, err := Parse([]byte(`{"devices":{"a":{"unlock_pin":"1234","fingerprint":true}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if d := c.Devices["a"]; !d.Fingerprint || d.UnlockPIN != "1234" {
		t.Fatalf("%+v", d)
	}
}

func TestExampleParses(t *testing.T) {
	if _, err := Parse([]byte(Example)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(Example, "expose_port") {
		t.Fatal("example should show expose_port")
	}
}

func TestOpenModeLoopbackOnly(t *testing.T) {
	if c, err := Parse([]byte(`{"devices":{"a":{}}}`)); err != nil || !c.Open() {
		t.Fatalf("default loopback open mode: %v", err)
	}
	for _, bad := range []string{
		`{"api":"0.0.0.0:7600","devices":{}}`,
		`{"listen":"100.64.0.1","devices":{}}`,
	} {
		if _, err := Parse([]byte(bad)); err == nil {
			t.Errorf("open mode on non-loopback accepted: %s", bad)
		}
	}
	ok := `{"api":"0.0.0.0:7600","listen":"0.0.0.0","users":{"a":"` + HashToken("x") + `"},"devices":{}}`
	if _, err := Parse([]byte(ok)); err != nil {
		t.Fatal(err)
	}
}

func TestReleaseConfig(t *testing.T) {
	base := func(extra string) error {
		_, err := Parse([]byte(`{"sdk":"/x",` + extra + `"devices":{"p1":{}}}`))
		return err
	}
	for extra, ok := range map[string]bool{
		``:                   true,
		`"release":"wipe",`:  true,
		`"release":"clear",`: false, // needs packages
		`"release":"clear","release_packages":["com.example.app"],`: true,
		`"release":"clear","release_packages":["not a pkg"],`:       false,
		`"release":"reboot",`:     false,
		`"health_interval":"0",`:  true,
		`"health_interval":"1s",`: false,
		`"lease_ttl":"0s",`:       false,
		`"lease_ttl":"5h",`:       false, // above max_lease_ttl
	} {
		if err := base(extra); (err == nil) != ok {
			t.Errorf("%s: err=%v, want ok=%v", extra, err, ok)
		}
	}
	c, _ := Parse([]byte(`{"sdk":"/x","reset_on_release":true,"devices":{}}`))
	if c.Release != ReleaseWipe || !*c.DisableAnimations {
		t.Fatalf("legacy reset_on_release must map to wipe: %+v", c)
	}
}

func TestIOSDevices(t *testing.T) {
	c, err := Parse([]byte(`{"sdk":"","devices":{"pixel-1":{},"iphone-1":{"platform":"ios","device_type":"iPhone 17 Pro","fingerprint":true}}}`))
	if err != nil {
		t.Fatal(err)
	}
	ios, android := c.Devices["iphone-1"], c.Devices["pixel-1"]
	if ios.Platform != PlatformIOS || ios.ConsolePort != 0 || ios.Profile != "" {
		t.Fatalf("iOS device must get no Android defaults: %+v", ios)
	}
	if android.Platform != PlatformAndroid || android.ConsolePort != DefaultConsoleBase {
		t.Fatalf("android defaults: %+v", android)
	}
	if !c.HasPlatform(PlatformIOS) || !c.HasPlatform(PlatformAndroid) {
		t.Fatal("HasPlatform")
	}
	if !strings.HasSuffix(c.LogPath("iphone-1"), "simulator.log") {
		t.Fatal(c.LogPath("iphone-1"))
	}
	for _, bad := range []string{
		`{"devices":{"a":{"platform":"windows"}}}`,
		`{"devices":{"a":{"platform":"ios","expose_port":15601}}}`,
		`{"devices":{"a":{"platform":"ios","unlock_pin":"1234"}}}`,
		`{"devices":{"a":{"platform":"ios","console_port":5600}}}`,
		`{"devices":{"ios":{"platform":"ios"}}}`,
		`{"devices":{"android":{}}}`,
	} {
		if _, err := Parse([]byte(bad)); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}
