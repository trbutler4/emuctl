# Maestro on the server

emuctl can run [Maestro](https://maestro.dev) flows on the emuctl host, next
to the device. Clients only need emuctl: no adb, Java, Xcode or Maestro on
their machine. This is the only way to drive an iOS simulator remotely, and
it works the same for Android.

```bash
emuctl run -apk-key "$key" -maestro flows/            # queue, install, run, release
emuctl run -device ios -apk app.tar.gz -maestro flows/login.yaml -out results/
emuctl maestro -e USER_EMAIL=qa@example.com -out results/ LEASE flows/   # on a lease you hold
```

The CLI packs the flow file or folder into a `.tar.gz` (skipping dot-folders
such as `.git` and `node_modules`, 64 MB max), uploads it, waits, prints
Maestro's output and exits with Maestro's exit code (124 on timeout).
`-out DIR` saves the JUnit `report.xml` and Maestro's test output
(screenshots, logs, commands JSON).

| Flag | |
| --- | --- |
| `-e KEY=VALUE` | flow variable, repeatable |
| `-include-tags`, `-exclude-tags` | comma-separated tags |
| `-timeout S` | run timeout, default 900, max 7200 |
| `-out DIR` | where to unpack the artifacts |
| `-root DIR` | upload DIR and run PATH inside it, so a flow can use `../subflows` |

From an agent, `emulator_maestro` takes `lease_id` and `flows_path` (plus
`env`, tags, `timeout_seconds` and `out_dir`). It returns pass or fail and
Maestro's output, and on failure the last screenshot as an image.

## Server setup

Install Maestro and a JDK as the user that runs `emuctl serve`:

```bash
brew install openjdk@17                  # or any JDK 17+
curl -fsSL https://get.maestro.mobile.dev | bash
emuctl doctor                            # "ok maestro 2.x"
```

emuctl looks for `maestro_path` in the config, then `maestro` on `PATH`, then
`~/.maestro/bin/maestro`. A launchd or systemd service has a minimal `PATH`,
so if `JAVA_HOME` is unset and `java` is not on `PATH`, emuctl uses Homebrew's
`openjdk@17`, `openjdk@21` or `openjdk` when present. If Maestro is missing,
the endpoint returns 501 and everything else works as before.

For iOS, Maestro's XCTest driver needs Xcode on the host that matches the
simulator runtime. The first run on a fresh simulator installs the driver
and can take several minutes. Set `MAESTRO_DRIVER_STARTUP_TIMEOUT`
(milliseconds) in the service environment if it times out on a slow host.

If every iOS run ends in `iOS driver not ready in time` and the
`xctest_runner_*.log` in the artifacts says `DTServiceHubClient failed to
bless service hub`, Xcode is older than the host macOS (seen with Xcode 26.6
on macOS 27.2). A longer timeout does not help. Install the Xcode that
matches the host macOS, or run a host macOS that the installed Xcode supports.

## Behaviour

- One run at a time per device. A second request gets 409.
- The run uses the caller's lease. The server renews the lease while the run
  lasts, so a long run does not expire it, and releasing the lease is still
  the caller's job (`run` does it for you).
- Android runs use the device's private adb server, so they never touch the
  shared adb server on 5037 or other devices.
- Uploads are unpacked into a temporary folder under the device's state
  directory and deleted afterwards. Links, devices and paths that escape the
  folder are refused. Env keys and tags are validated before Maestro starts.
- Each run counts in `emuctl_maestro_runs_total{device,result}`.
- Each Maestro run is a JVM of about one core and 1 GB. `emuctl doctor`
  adds that to its sizing estimate when Maestro is installed.

## API

`POST /v1/leases/{id}/maestro`, `multipart/form-data` with two parts in this
order:

- `request`: JSON `{"flows": ["login.yaml"], "env": {"K": "V"},
  "include_tags": [], "exclude_tags": [], "timeout_seconds": 900}`. Every
  field is optional. Empty `flows` runs the whole upload.
- `flows`: a `.tar.gz` of the flows.

The response is JSON `{"exit_code", "passed", "timed_out", "seconds",
"output", "artifacts", "last_screenshot"}`. `output` is the tail of Maestro's
output, `artifacts` a base64 zip and `last_screenshot` a base64 PNG.
