package emulator

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/trbutler4/emuctl/pkg/device"
)

var _ device.Backend = (*Emulator)(nil)

func (e *Emulator) Platform() string { return device.Android }

// process is one running emulator.
type process struct {
	cmd  *exec.Cmd
	log  *os.File
	done chan struct{}
	err  error
}

func (p *process) Wait() error { <-p.done; return p.err }
func (p *process) Kill()       { p.cmd.Process.Kill() }
func (p *process) PID() int    { return p.cmd.Process.Pid }

// Start launches the emulator, wiping user data first when wipe is set.
// Output goes to the device log.
func (e *Emulator) Start(ctx context.Context, wipe bool) (device.Instance, error) {
	cmd, logf, err := e.Command(ctx)
	if err != nil {
		return nil, err
	}
	if wipe {
		cmd.Args = append(cmd.Args, "-wipe-data")
	}
	if err := cmd.Start(); err != nil {
		logf.Close()
		return nil, err
	}
	p := &process{cmd: cmd, log: logf, done: make(chan struct{})}
	go func() {
		p.err = cmd.Wait()
		logf.Close()
		close(p.done)
	}()
	return p, nil
}

// Install runs `adb install -r -g` with the APK at path.
func (e *Emulator) Install(ctx context.Context, path string) (string, error) {
	if err := e.Connect(ctx); err != nil {
		return "", fmt.Errorf("device not reachable: %w", err)
	}
	raw, err := e.ADB(ctx, "install", "-r", "-g", path)
	if err != nil || !strings.Contains(string(raw), "Success") {
		return "", fmt.Errorf("adb install failed: %v %s", err, strings.TrimSpace(string(raw)))
	}
	return strings.TrimSpace(string(raw)), nil
}

// MaestroTarget points Maestro at this emulator through its private adb
// server, so it never touches the user's default adb server.
func (e *Emulator) MaestroTarget() (string, []string) {
	tools := filepath.Join(e.Cfg.SDK, "platform-tools")
	return fmt.Sprintf("127.0.0.1:%d", e.ADBPort()), []string{
		"ANDROID_ADB_SERVER_PORT=" + strconv.Itoa(e.privateServerPort()),
		"ANDROID_SDK_ROOT=" + e.Cfg.SDK,
		"ANDROID_HOME=" + e.Cfg.SDK,
		"PATH=" + tools + string(os.PathListSeparator) + os.Getenv("PATH"),
	}
}
