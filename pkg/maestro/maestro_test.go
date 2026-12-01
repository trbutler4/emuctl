package maestro

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

type entry struct {
	name, body string
	typ        byte
	link       string
}

func tarball(t *testing.T, es ...entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range es {
		h := &tar.Header{Name: e.name, Mode: 0o644, Typeflag: e.typ, Linkname: e.link}
		if e.typ == 0 {
			h.Typeflag = tar.TypeReg
		}
		if h.Typeflag == tar.TypeReg {
			h.Size = int64(len(e.body))
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		io.WriteString(tw, e.body)
	}
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

func TestUnpack(t *testing.T) {
	dir := t.TempDir()
	err := Unpack(bytes.NewReader(tarball(t,
		entry{name: "./", typ: tar.TypeDir},
		entry{name: "sub/", typ: tar.TypeDir},
		entry{name: "sub/login.yaml", body: "appId: x"},
		entry{name: "home.yaml", body: "appId: y"})), dir)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "sub", "login.yaml"))
	if err != nil || string(b) != "appId: x" {
		t.Fatalf("login.yaml = %q %v", b, err)
	}
}

func TestUnpackRefusesEscapes(t *testing.T) {
	cases := map[string][]entry{
		"dotdot":   {{name: "../evil.yaml", body: "x"}},
		"nested":   {{name: "a/../../evil.yaml", body: "x"}},
		"absolute": {{name: "/tmp/evil.yaml", body: "x"}},
		"symlink":  {{name: "link", typ: tar.TypeSymlink, link: "/etc/passwd"}},
		"hardlink": {{name: "link", typ: tar.TypeLink, link: "/etc/passwd"}},
		"empty":    {{name: "d/", typ: tar.TypeDir}},
		"dup":      {{name: "a.yaml", body: "1"}, {name: "a.yaml", body: "2"}},
	}
	for name, es := range cases {
		t.Run(name, func(t *testing.T) {
			parent := t.TempDir()
			dir := filepath.Join(parent, "in")
			os.Mkdir(dir, 0o700)
			if err := Unpack(bytes.NewReader(tarball(t, es...)), dir); err == nil {
				t.Fatal("want error")
			}
			if _, err := os.Stat(filepath.Join(parent, "evil.yaml")); err == nil {
				t.Fatal("file escaped the upload dir")
			}
		})
	}
	if err := Unpack(strings.NewReader("not gzip"), t.TempDir()); err == nil {
		t.Fatal("non-gzip must fail")
	}
}

func TestValidate(t *testing.T) {
	ok := Request{Flows: []string{"a.yaml", "sub/b.yaml"}, Env: map[string]string{"USER_EMAIL": "a@b"},
		IncludeTags: []string{"smoke"}, TimeoutSeconds: 60}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	bad := []Request{
		{Env: map[string]string{"A=B": "x"}},
		{Env: map[string]string{"-e": "x"}},
		{IncludeTags: []string{"a b"}},
		{ExcludeTags: []string{"--flag"}},
		{Flows: []string{"../x.yaml"}},
		{Flows: []string{"/abs.yaml"}},
		{Flows: []string{"--debug-output=/etc"}},
		{TimeoutSeconds: 7201},
		{TimeoutSeconds: -1},
	}
	for _, r := range bad {
		if err := r.Validate(); err == nil {
			t.Errorf("%+v: want error", r)
		}
	}
}

func TestArgs(t *testing.T) {
	r := Request{Env: map[string]string{"B": "2", "A": "1"}, IncludeTags: []string{"x", "y"}}
	got := strings.Join(r.Args("emulator-5554", "/out"), " ")
	want := "test --device emulator-5554 --format JUNIT --output /out/report.xml --test-output-dir /out/run --no-ansi -e A=1 -e B=2 --include-tags x,y -- ."
	if got != want {
		t.Fatalf("args\n got %s\nwant %s", got, want)
	}
	r = Request{Flows: []string{"a.yaml"}}
	if a := r.Args("U", "/o"); !slices.Equal(a[len(a)-2:], []string{"--", "a.yaml"}) {
		t.Fatalf("flows go after --: %v", a)
	}
}

func outDir(args []string) string {
	for i, a := range args {
		if a == "--test-output-dir" {
			return args[i+1]
		}
	}
	return ""
}

func TestRun(t *testing.T) {
	flows := tarball(t, entry{name: "login.yaml", body: "appId: x"})
	var gotDir string
	var gotArgs []string
	m := &Runner{run: func(ctx context.Context, dir string, args []string, out io.Writer) (int, error) {
		gotDir, gotArgs = dir, args
		run := outDir(args)
		os.MkdirAll(run, 0o700)
		os.WriteFile(filepath.Join(run, "early.png"), []byte("old"), 0o600)
		time.Sleep(10 * time.Millisecond)
		os.WriteFile(filepath.Join(run, "fail.png"), []byte("new"), 0o600)
		fmt.Fprintln(out, "Login FAILED")
		return 1, nil
	}}
	work := t.TempDir()
	res, err := m.Run(context.Background(), work, "UDID-1", bytes.NewReader(flows), Request{Flows: []string{"login.yaml"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Passed || res.ExitCode != 1 || !strings.Contains(res.Output, "Login FAILED") {
		t.Fatalf("result: %+v", res)
	}
	if gotDir != filepath.Join(work, "flows") || gotArgs[2] != "UDID-1" {
		t.Fatalf("dir %s args %v", gotDir, gotArgs)
	}
	if string(res.LastScreenshot) != "new" {
		t.Fatalf("last screenshot = %q, want the newest PNG", res.LastScreenshot)
	}
	zr, err := zip.NewReader(bytes.NewReader(res.Artifacts), int64(len(res.Artifacts)))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, f := range zr.File {
		names = append(names, f.Name)
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"run/early.png", "run/fail.png"}) {
		t.Fatalf("artifacts: %v", names)
	}
}

func TestRunMissingFlow(t *testing.T) {
	m := &Runner{run: func(context.Context, string, []string, io.Writer) (int, error) {
		t.Fatal("must not run")
		return 0, nil
	}}
	_, err := m.Run(context.Background(), t.TempDir(), "d", bytes.NewReader(tarball(t, entry{name: "a.yaml", body: "x"})),
		Request{Flows: []string{"b.yaml"}}, nil)
	if err == nil || !strings.Contains(err.Error(), "not in the upload") {
		t.Fatalf("err = %v", err)
	}
}

func TestRunTimeout(t *testing.T) {
	m := &Runner{run: func(ctx context.Context, _ string, _ []string, _ io.Writer) (int, error) {
		<-ctx.Done()
		return -1, ctx.Err()
	}}
	res, err := m.Run(context.Background(), t.TempDir(), "d", bytes.NewReader(tarball(t, entry{name: "a.yaml", body: "x"})),
		Request{TimeoutSeconds: 1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !res.TimedOut || res.Passed {
		t.Fatalf("result: %+v", res)
	}
}

func TestTail(t *testing.T) {
	tl := tail{max: 10}
	io.WriteString(&tl, "0123456789abcdef")
	if s := tl.String(); !strings.HasSuffix(s, "6789abcdef") || !strings.HasPrefix(s, "[...]") {
		t.Fatalf("tail = %q", s)
	}
}
