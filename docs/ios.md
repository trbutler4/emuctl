# iOS simulators

emuctl can lease Xcode iOS Simulators alongside (or instead of) Android
emulators. Same queue, same API, CLI and MCP tools. The server drives them
with `xcrun simctl`.

## Requirements (server)

- macOS on Apple silicon with full Xcode selected
  (`sudo xcode-select -s /Applications/Xcode.app`, license accepted,
  `xcodebuild -runFirstLaunch`) and an iOS runtime
  (`xcodebuild -downloadPlatform iOS`). No Apple ID is needed.
- `emuctl serve` running as the user logged in to the desktop. On a
  headless Mac or macOS VM, turn on automatic login.
- `emuctl doctor` checks all of this.

A macOS VM works (UTM, Tart, ...): simulators are not VMs, so no nested
virtualization is needed.

## Config

```json
{
  "release": "clear",
  "release_packages": ["com.example.app"],
  "devices": {
    "iphone-1": { "platform": "ios" },
    "iphone-2": { "platform": "ios", "device_type": "iPhone 17 Pro Max", "runtime": "iOS 26.5", "fingerprint": true, "window": true }
  }
}
```

| Key | |
| --- | --- |
| `platform` | `"ios"` (default `"android"`) |
| `device_type` | name or identifier from `xcrun simctl list devicetypes`. Default: newest iPhone Pro |
| `runtime` | `"iOS 26.5"`, `"26.5"` or a runtime identifier. Default: newest installed iOS |
| `fingerprint` | enroll Face ID / Touch ID after boot, so `finger`/`unlock` can answer biometric prompts |
| `window` | open Simulator.app on the device (for watching over Screen Sharing) |

emuctl creates and owns a simulator named `emuctl-<device>`. It reuses it
across restarts and never touches simulators with other names.
`expose_port`, `console_port` and `unlock_pin` are Android only. The device
names `ios` and `android` are reserved.

## Using a leased simulator

- **Pick one:** `emuctl run -device ios ...` or MCP `emulator_acquire
  device="ios"` leases any iOS device. A device name works as before.
- **Install:** upload a `.tar.gz`/`.zip` holding one `.app` built for the
  `iphonesimulator` SDK (`tar -czf App.app.tgz App.app`). The APK store
  holds these too: `emuctl apk put ios-<fingerprint> App.app.tgz`.
- **Shell:** a simctl subcommand on your simulator, with the UDID filled in:
  `launch BUNDLE`, `terminate BUNDLE`, `openurl URL`, `listapps`, `appinfo`,
  `privacy`, `location`, `ui`, `status_bar`, `uninstall`, `getenv`,
  `pbpaste`. `spawn`, `io`, `keychain` and anything else that can read or
  run host files is refused.
- **Screenshots** come from simctl and include system prompts.
- **finger 1** sends a matching face/finger, other ids a non-match.
  `unlock` sends a match but cannot tell whether a prompt cleared, so
  confirm with a screenshot.
- **Reset** shuts down and boots again. `wipe` runs `simctl erase` (removes
  apps and data).
- `emuctl run` exports `EMUCTL_PLATFORM=ios` and `EMUCTL_SERIAL` /
  `EMUCTL_UDID` (the UDID on the server) instead of `ANDROID_SERIAL`.

There is no adb-style port for iOS, so tap and type automation has to run on
the server. `emuctl run -maestro flows/` (or `emulator_maestro`) does that
for Maestro, see [maestro.md](maestro.md).

## Between leases

- `"release": "clear"` terminates each of `release_packages`, empties its
  data container, resets its privacy grants and resets the simulator
  keychain (shared by all apps). The app stays installed.
- `"wipe"` erases the simulator.
- `disable_animations` turns on Reduce Motion.

## Health

A simulator is healthy while CoreSimulator reports it `Booted`. A
simulator that shuts down or is deleted is restarted (or recreated) like a
crashed emulator. A slow or failing `simctl` is inconclusive, not broken.

## Sizing

simctl has no per-device limits. Budget about 2 cores and 2 GB per booted
simulator, more while building.
