package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/trbutler4/emuctl/pkg/config"
	"github.com/trbutler4/emuctl/pkg/simulator"
)

// doctorIOS checks that iOS simulator devices can start: macOS, Xcode,
// simctl, a GUI session and an iOS runtime matching each device.
func doctorIOS(c *config.Config, check func(ok bool, what, fix string)) {
	if !check2(check, runtime.GOOS == "darwin", "macOS host (iOS devices)", "iOS simulators need macOS with Xcode") {
		return
	}
	dev, err := exec.Command("xcode-select", "-p").Output()
	path := strings.TrimSpace(string(dev))
	if !check2(check, err == nil && strings.Contains(path, ".app/"), "full Xcode selected ("+path+")",
		"install Xcode, then: sudo xcode-select -s /Applications/Xcode.app && sudo xcodebuild -license accept && xcodebuild -runFirstLaunch") {
		return
	}
	if out, err := exec.Command("xcodebuild", "-version").Output(); err == nil {
		fmt.Println("note ", strings.ReplaceAll(strings.TrimSpace(string(out)), "\n", ", "))
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	_, err = exec.CommandContext(ctx, "xcrun", "simctl", "list", "-j", "runtimes").Output()
	if !check2(check, err == nil, "xcrun simctl works", fmt.Sprint(err)) {
		return
	}
	// Simulators boot without a login session, but Simulator.app, Face ID
	// and many apps need the console user to be the one running emuctl.
	if out, err := exec.Command("stat", "-f", "%Su", "/dev/console").Output(); err == nil {
		console := strings.TrimSpace(string(out))
		me := os.Getenv("USER")
		check(console == me, "GUI session for "+me+" (console user: "+console+")",
			"log in to the desktop as "+me+" (enable automatic login on a headless Mac or VM)")
	}
	for _, name := range c.Names() {
		if c.Devices[name].Platform != config.PlatformIOS {
			continue
		}
		s, err := simulator.New(c, name)
		if err != nil {
			check(false, name, err.Error())
			continue
		}
		rt, typ, udid, err := s.Plan(ctx)
		switch {
		case err != nil:
			check(false, name+": iOS runtime and device type", err.Error()+" (list them with: xcrun simctl list runtimes)")
		case udid != "":
			check(true, fmt.Sprintf("%s: simulator %s exists (%s, %s)", name, udid, short(typ), short(rt)), "")
		default:
			check(true, fmt.Sprintf("%s: will create %s on %s", name, short(typ), short(rt)), "")
		}
	}
}

func check2(check func(bool, string, string), ok bool, what, fix string) bool {
	check(ok, what, fix)
	return ok
}

// short trims the CoreSimulator prefixes from an identifier.
func short(id string) string {
	for _, p := range []string{"com.apple.CoreSimulator.SimRuntime.", "com.apple.CoreSimulator.SimDeviceType."} {
		id = strings.TrimPrefix(id, p)
	}
	return id
}
