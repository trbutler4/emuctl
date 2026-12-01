// Package device defines what the service needs from a device backend. The
// Android emulator (pkg/emulator) and the iOS Simulator (pkg/simulator) both
// implement Backend, so leases, health checks, release cleanup and the API
// work the same on either platform.
package device

import "context"

// Platforms.
const (
	Android = "android"
	IOS     = "ios"
)

// Health is the result of a bounded device check.
type Health int

const (
	// Healthy: the device answered and reports it has booted.
	Healthy Health = iota
	// Unknown: the check itself failed (timeout, tool error). This is not
	// evidence the device is broken, so callers must not tear it down.
	Unknown
	// Broken: positive evidence the device is unusable.
	Broken
)

func (h Health) String() string {
	return [...]string{"healthy", "unknown", "broken"}[h]
}

// UnlockResult reports what UnlockScreen found and did.
type UnlockResult struct {
	Found   []string `json:"found"`           // prompts seen, in order
	Actions []string `json:"actions"`         // what emuctl did about them
	Focus   string   `json:"focus"`           // focused window afterwards
	Cleared bool     `json:"cleared"`         // nothing asks for credentials any more
	Error   string   `json:"error,omitempty"` // why it is still locked
}

// Instance is one running boot of a device. Wait returns when the device
// stops (crash, shutdown or Kill). Kill stops it.
type Instance interface {
	Wait() error
	Kill()
	PID() int // 0 when there is no host process to report
}

// Ops are the operations the release and health paths use. Tests
// substitute fakes for them.
type Ops interface {
	Check(ctx context.Context) (Health, error)
	ClearPackages(ctx context.Context, pkgs []string) error
	DisableAnimations(ctx context.Context) error
	Shell(ctx context.Context, command string) ([]byte, int, error)
	KeepAwake(ctx context.Context) error
	EnsurePIN(ctx context.Context) error
	EnsureFingerprint(ctx context.Context) error
}

// Backend is one supervised device.
type Backend interface {
	Ops
	Platform() string
	// Serial identifies the device to platform tools: the adb serial on
	// Android, the simulator UDID on iOS.
	Serial() string
	// ReapStale stops leftovers from an earlier emuctl and reports how many.
	ReapStale(ctx context.Context) (int, error)
	// Create makes the device if it does not exist yet. It never replaces one.
	Create(ctx context.Context) error
	// Start boots the device, erasing user data first when wipe is set.
	// Tool output goes to the device log (Config.LogPath).
	Start(ctx context.Context, wipe bool) (Instance, error)
	// WaitBooted blocks until the device is usable or ctx expires.
	WaitBooted(ctx context.Context) error
	// Connect makes the device reachable for the calls below.
	Connect(ctx context.Context) error
	Screenshot(ctx context.Context) ([]byte, error)
	// HostScreenshot captures the display from outside the guest OS.
	HostScreenshot(ctx context.Context) ([]byte, error)
	UnlockScreen(ctx context.Context) UnlockResult
	FingerTouch(ctx context.Context, id int) error
	// Install installs the app at path (an APK on Android, a .tar.gz, .tar
	// or .zip of a simulator .app on iOS) and returns tool output.
	Install(ctx context.Context, path string) (string, error)
	// MaestroTarget is how Maestro on the emuctl host reaches the device:
	// its --device id and any environment it needs.
	MaestroTarget() (deviceID string, env []string)
}
