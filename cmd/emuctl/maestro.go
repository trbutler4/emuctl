package main

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/trbutler4/emuctl/pkg/client"
	"github.com/trbutler4/emuctl/pkg/config"
)

// maestroFlags are shared by `emuctl maestro` and `emuctl run -maestro`.
type maestroFlags struct {
	env      multi
	include  string
	exclude  string
	timeout  int
	out      string
	root     string
	flowPath string
}

func (m *maestroFlags) register(fs *flag.FlagSet) {
	fs.Var(&m.env, "e", "KEY=VALUE passed to the flows (repeatable)")
	fs.StringVar(&m.include, "include-tags", "", "comma-separated tags to run")
	fs.StringVar(&m.exclude, "exclude-tags", "", "comma-separated tags to skip")
	fs.IntVar(&m.timeout, "timeout", 0, "run timeout in seconds (default 900, max 7200)")
	fs.StringVar(&m.out, "out", "", "directory for the report, screenshots and logs (default: none)")
	fs.StringVar(&m.root, "root", "", "folder to upload when PATH is inside it, so flows can reach ../subflows (default: PATH's folder)")
}

func (m *maestroFlags) request(flow string) (client.MaestroRequest, error) {
	req := client.MaestroRequest{TimeoutSeconds: m.timeout, Env: map[string]string{}}
	if flow != "." {
		req.Flows = []string{flow}
	}
	for _, kv := range m.env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			return req, fmt.Errorf("-e %q: want KEY=VALUE", kv)
		}
		req.Env[k] = v
	}
	split := func(s string) []string {
		if s == "" {
			return nil
		}
		return strings.Split(s, ",")
	}
	req.IncludeTags, req.ExcludeTags = split(m.include), split(m.exclude)
	return req, nil
}

// runMaestro packs path, runs it on the leased device on the server, prints
// the output and saves artifacts. It returns maestro's exit code.
func runMaestroOn(ctx context.Context, c *client.Client, lease, path string, m *maestroFlags) (int, error) {
	tarball, flow, err := client.TarFlows(path)
	if m.root != "" {
		rel, rerr := filepath.Rel(m.root, path)
		if rerr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return 2, fmt.Errorf("-root %s does not contain %s", m.root, path)
		}
		var root string
		tarball, root, err = client.TarFlows(m.root)
		flow = filepath.ToSlash(rel)
		if root != "." {
			return 2, fmt.Errorf("-root must be a folder")
		}
	}
	if err != nil {
		return 1, err
	}
	req, err := m.request(flow)
	if err != nil {
		return 2, err
	}
	fmt.Fprintf(os.Stderr, "emuctl: running maestro on the server (%d KB of flows)\n", len(tarball)>>10)
	res, err := c.Maestro(ctx, lease, tarball, req)
	if err != nil {
		return 1, err
	}
	fmt.Print(res.Output)
	if m.out != "" {
		if err := unzipTo(res.Artifacts, m.out); err != nil {
			return 1, fmt.Errorf("save artifacts: %w", err)
		}
		fmt.Fprintf(os.Stderr, "emuctl: artifacts in %s\n", m.out)
	}
	switch {
	case res.TimedOut:
		fmt.Fprintf(os.Stderr, "emuctl: maestro timed out after %.0fs\n", res.Seconds)
		return 124, nil
	case res.Passed:
		fmt.Fprintf(os.Stderr, "emuctl: maestro passed in %.0fs\n", res.Seconds)
	default:
		fmt.Fprintf(os.Stderr, "emuctl: maestro failed (exit %d) in %.0fs\n", res.ExitCode, res.Seconds)
	}
	return res.ExitCode, nil
}

// maestroCmd is `emuctl maestro [flags] LEASE PATH`.
func maestroCmd(ctx context.Context, args []string) (int, error) {
	fs := flag.NewFlagSet("maestro", flag.ExitOnError)
	var m maestroFlags
	m.register(fs)
	fs.Parse(args)
	if fs.NArg() != 2 {
		return 2, errors.New("usage: emuctl maestro [-e K=V] [-out DIR] [-timeout S] LEASE FLOW_FILE_OR_DIR")
	}
	c := client.FromEnv()
	defer c.Close()
	return runMaestroOn(ctx, c, fs.Arg(0), fs.Arg(1), &m)
}

// doctorMaestro reports whether server-side Maestro runs will work. Maestro
// is optional (only POST .../maestro needs it), so problems are notes.
func doctorMaestro(c *config.Config) {
	bin, err := c.MaestroBin()
	if err != nil {
		fmt.Println("note  emuctl maestro unavailable:", err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "--version")
	cmd.Env = append(os.Environ(), "MAESTRO_CLI_NO_ANALYTICS=1")
	out, err := cmd.CombinedOutput()
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	last := lines[len(lines)-1]
	if err != nil {
		fmt.Printf("note  maestro at %s does not run (%v): %s\n", bin, err, last)
		fmt.Println("      it needs Java 17+: brew install openjdk@17, or set JAVA_HOME for the emuctl service")
		return
	}
	fmt.Printf("ok    maestro %s (%s) for emuctl maestro\n", last, bin)
}

// unzipTo writes a zip archive into dir, refusing paths that escape it.
func unzipTo(b []byte, dir string) error {
	if len(b) == 0 {
		return nil
	}
	zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		return err
	}
	for _, f := range zr.File {
		name := filepath.Clean(filepath.FromSlash(f.Name))
		if filepath.IsAbs(name) || name == ".." || strings.HasPrefix(name, ".."+string(filepath.Separator)) {
			return fmt.Errorf("bad path %q in artifacts", f.Name)
		}
		dst := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		w, err := os.Create(dst)
		if err != nil {
			rc.Close()
			return err
		}
		_, err = io.Copy(w, rc)
		rc.Close()
		w.Close()
		if err != nil {
			return err
		}
	}
	return nil
}
