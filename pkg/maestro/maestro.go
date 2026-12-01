// Package maestro runs Maestro flows on the emuctl host, against a leased
// device. Running beside the device keeps every driver round trip local, so
// clients need neither adb, Java nor Maestro, and Android and iOS work alike.
package maestro

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Limits.
const (
	MaxUpload    = 64 << 20  // flows tarball
	MaxUnpacked  = 256 << 20 // total bytes after unpacking
	MaxArtifacts = 32 << 20  // zip returned to the client; larger files are left out
	MaxLog       = 4 << 20   // maestro output kept for the result
)

// Request is one run.
type Request struct {
	// Flows are paths inside the uploaded tarball (files or folders).
	// Empty runs the whole tarball root.
	Flows []string `json:"flows"`
	// Env becomes -e KEY=VALUE.
	Env map[string]string `json:"env"`
	// IncludeTags / ExcludeTags filter flows.
	IncludeTags []string `json:"include_tags"`
	ExcludeTags []string `json:"exclude_tags"`
	// Timeout bounds the run. Default 15m, max 2h.
	TimeoutSeconds int `json:"timeout_seconds"`
}

// Result is returned to the client.
type Result struct {
	ExitCode  int     `json:"exit_code"`
	Passed    bool    `json:"passed"`
	TimedOut  bool    `json:"timed_out,omitempty"`
	Seconds   float64 `json:"seconds"`
	Output    string  `json:"output"`              // tail of maestro's output
	Artifacts []byte  `json:"artifacts,omitempty"` // zip: report, screenshots, logs
	// LastScreenshot is the newest PNG maestro wrote, for agents.
	LastScreenshot []byte `json:"last_screenshot,omitempty"`
}

// Runner runs maestro. Bin defaults to "maestro" on PATH.
type Runner struct {
	Bin string
	// Env is added to maestro's environment (e.g. JAVA_HOME, PATH).
	Env []string
	// run replaces exec for tests.
	run func(ctx context.Context, dir string, args []string, out io.Writer) (int, error)
}

var keyRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
var tagRE = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.:-]*$`)

// Validate checks a request before any work.
func (r *Request) Validate() error {
	for k := range r.Env {
		if !keyRE.MatchString(k) {
			return fmt.Errorf("env key %q must match %s", k, keyRE)
		}
	}
	for _, t := range append(append([]string{}, r.IncludeTags...), r.ExcludeTags...) {
		if !tagRE.MatchString(t) {
			return fmt.Errorf("tag %q must match %s", t, tagRE)
		}
	}
	for _, f := range r.Flows {
		if err := safeRel(f); err != nil {
			return fmt.Errorf("flow %q: %w", f, err)
		}
	}
	if r.TimeoutSeconds < 0 || r.TimeoutSeconds > 7200 {
		return errors.New("timeout_seconds must be 0-7200")
	}
	return nil
}

func safeRel(p string) error {
	if p == "" || filepath.IsAbs(p) || strings.HasPrefix(p, "-") {
		return errors.New("must be a relative path")
	}
	c := filepath.Clean(p)
	if c == ".." || strings.HasPrefix(c, "../") {
		return errors.New("must stay inside the upload")
	}
	return nil
}

// Unpack extracts a gzipped tarball of flows into dir. It refuses links,
// devices, absolute or escaping paths, and archives over MaxUnpacked.
func Unpack(r io.Reader, dir string) error {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return fmt.Errorf("flows must be a .tar.gz: %w", err)
	}
	tr := tar.NewReader(gz)
	var total int64
	files := 0
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("read tarball: %w", err)
		}
		name := strings.TrimPrefix(h.Name, "./")
		if name == "" || name == "." {
			continue
		}
		if err := safeRel(name); err != nil {
			return fmt.Errorf("%q: %w", h.Name, err)
		}
		dst := filepath.Join(dir, filepath.Clean(name))
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(dst, 0o700); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
				return err
			}
			f, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
			if err != nil {
				return err
			}
			n, err := io.Copy(f, io.LimitReader(tr, MaxUnpacked-total+1))
			f.Close()
			if err != nil {
				return err
			}
			if total += n; total > MaxUnpacked {
				return fmt.Errorf("flows unpack to more than %d MB", MaxUnpacked>>20)
			}
			files++
		default:
			// Symlinks could point outside the sandbox; nothing else is needed.
			return fmt.Errorf("%q: only files and folders are allowed", h.Name)
		}
	}
	if files == 0 {
		return errors.New("tarball holds no files")
	}
	return nil
}

// Args builds the maestro command line. device is the adb serial or UDID.
func (r *Request) Args(device, outDir string) []string {
	args := []string{"test", "--device", device,
		"--format", "JUNIT", "--output", filepath.Join(outDir, "report.xml"),
		"--test-output-dir", filepath.Join(outDir, "run"),
		"--no-ansi"}
	for _, k := range sortedKeys(r.Env) {
		args = append(args, "-e", k+"="+r.Env[k])
	}
	if len(r.IncludeTags) > 0 {
		args = append(args, "--include-tags", strings.Join(r.IncludeTags, ","))
	}
	if len(r.ExcludeTags) > 0 {
		args = append(args, "--exclude-tags", strings.Join(r.ExcludeTags, ","))
	}
	flows := r.Flows
	if len(flows) == 0 {
		flows = []string{"."}
	}
	return append(append(args, "--"), flows...)
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keys[j] < keys[j-1]; j-- {
			keys[j], keys[j-1] = keys[j-1], keys[j]
		}
	}
	return keys
}

// Run unpacks flows into work, runs maestro against device and collects
// artifacts. live, if set, receives output as it is produced.
func (m *Runner) Run(ctx context.Context, work, device string, flows io.Reader, req Request, live io.Writer) (Result, error) {
	if err := req.Validate(); err != nil {
		return Result{}, err
	}
	src, out := filepath.Join(work, "flows"), filepath.Join(work, "out")
	for _, d := range []string{src, out} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return Result{}, err
		}
	}
	if err := Unpack(io.LimitReader(flows, MaxUpload+1), src); err != nil {
		return Result{}, err
	}
	for _, f := range req.Flows {
		if _, err := os.Stat(filepath.Join(src, f)); err != nil {
			return Result{}, fmt.Errorf("flow %q is not in the upload", f)
		}
	}
	timeout := 15 * time.Minute
	if req.TimeoutSeconds > 0 {
		timeout = time.Duration(req.TimeoutSeconds) * time.Second
	}
	rctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var buf tail
	buf.max = MaxLog
	w := io.Writer(&buf)
	if live != nil {
		w = io.MultiWriter(&buf, live)
	}
	start := time.Now()
	code, err := m.exec(rctx, src, req.Args(device, out), w)
	res := Result{ExitCode: code, Seconds: time.Since(start).Seconds(), Output: buf.String()}
	if rctx.Err() == context.DeadlineExceeded {
		res.TimedOut, res.ExitCode = true, -1
	} else if err != nil {
		return res, err
	}
	res.Passed = res.ExitCode == 0 && !res.TimedOut
	res.Artifacts, res.LastScreenshot = collect(out)
	return res, nil
}

func (m *Runner) exec(ctx context.Context, dir string, args []string, out io.Writer) (int, error) {
	if m.run != nil {
		return m.run(ctx, dir, args, out)
	}
	bin := m.Bin
	if bin == "" {
		bin = "maestro"
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = dir
	cmd.Env = append(append(os.Environ(), "MAESTRO_CLI_NO_ANALYTICS=1", "MAESTRO_CLI_ANALYSIS_NOTIFICATION_DISABLED=true"), m.Env...)
	if jh := javaHome(); jh != "" {
		cmd.Env = append(cmd.Env, "JAVA_HOME="+jh)
	}
	cmd.Stdout, cmd.Stderr = out, out
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = 15 * time.Second
	err := cmd.Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode(), nil
	}
	if err != nil {
		return -1, fmt.Errorf("run maestro: %w", err)
	}
	return 0, nil
}

// javaHome returns a JDK for maestro when the environment has none: a
// service started by launchd or systemd lacks the shell's JAVA_HOME and PATH,
// and Homebrew's openjdk is keg-only. Empty means leave the environment as is.
func javaHome() string {
	if os.Getenv("JAVA_HOME") != "" {
		return ""
	}
	if _, err := exec.LookPath("java"); err == nil {
		return ""
	}
	for _, p := range []string{
		"/opt/homebrew/opt/openjdk@17", "/opt/homebrew/opt/openjdk@21", "/opt/homebrew/opt/openjdk",
		"/usr/local/opt/openjdk@17", "/usr/local/opt/openjdk",
	} {
		if _, err := os.Stat(filepath.Join(p, "bin", "java")); err == nil {
			return p
		}
	}
	return ""
}

// collect zips out, skipping files once MaxArtifacts is reached, and
// returns the newest PNG.
func collect(out string) ([]byte, []byte) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	var newest string
	var newestT time.Time
	var total int64
	filepath.WalkDir(out, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		if strings.EqualFold(filepath.Ext(p), ".png") && info.ModTime().After(newestT) {
			newest, newestT = p, info.ModTime()
		}
		if total+info.Size() > MaxArtifacts {
			return nil
		}
		rel, _ := filepath.Rel(out, p)
		f, err := os.Open(p)
		if err != nil {
			return nil
		}
		defer f.Close()
		w, err := zw.Create(filepath.ToSlash(rel))
		if err != nil {
			return nil
		}
		n, _ := io.Copy(w, f)
		total += n
		return nil
	})
	zw.Close()
	var png []byte
	if newest != "" {
		png, _ = os.ReadFile(newest)
	}
	return buf.Bytes(), png
}

// tail keeps the last max bytes written.
type tail struct {
	b   []byte
	max int
}

func (t *tail) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > t.max {
		t.b = append([]byte("[...]\n"), t.b[len(t.b)-t.max:]...)
	}
	return len(p), nil
}

func (t *tail) String() string { return string(t.b) }
