package service

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/trbutler4/emuctl/pkg/client"
	"github.com/trbutler4/emuctl/pkg/maestro"
)

func TestMaestroEndpoint(t *testing.T) {
	s, srv := testService(t)
	ctx := context.Background()
	alice := &client.Client{Base: srv.URL, Token: "a", HTTP: srv.Client()}
	bob := &client.Client{Base: srv.URL, Token: "b", HTTP: srv.Client()}

	var gotDevice string
	var gotReq maestro.Request
	var gotFiles []string
	release := make(chan struct{})
	var calls atomic.Int32
	s.maestroFn = func(ctx context.Context, work, device string, flows io.Reader, req maestro.Request) (maestro.Result, error) {
		calls.Add(1)
		gotDevice, gotReq = device, req
		dir := filepath.Join(work, "flows")
		os.MkdirAll(dir, 0o700)
		if err := maestro.Unpack(flows, dir); err != nil {
			return maestro.Result{}, err
		}
		filepath.WalkDir(dir, func(p string, d os.DirEntry, _ error) error {
			if !d.IsDir() {
				rel, _ := filepath.Rel(dir, p)
				gotFiles = append(gotFiles, filepath.ToSlash(rel))
			}
			return nil
		})
		if req.Env["BLOCK"] == "1" {
			<-release
		}
		return maestro.Result{ExitCode: 1, Output: "flow failed", LastScreenshot: []byte("png")}, nil
	}

	src := t.TempDir()
	os.MkdirAll(filepath.Join(src, "sub"), 0o755)
	os.MkdirAll(filepath.Join(src, ".git"), 0o755)
	os.WriteFile(filepath.Join(src, "sub", "login.yaml"), []byte("appId: x"), 0o644)
	os.WriteFile(filepath.Join(src, ".git", "HEAD"), []byte("ref"), 0o644)
	tarball, flow, err := client.TarFlows(src)
	if err != nil || flow != "." {
		t.Fatalf("tar: %q %v", flow, err)
	}

	l, err := alice.Acquire(ctx, "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bob.Maestro(ctx, l.ID, tarball, client.MaestroRequest{}); err == nil {
		t.Fatal("bob must not run maestro on alice's lease")
	}
	res, err := alice.Maestro(ctx, l.ID, tarball, client.MaestroRequest{Env: map[string]string{"USER": "qa"}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Passed || res.ExitCode != 1 || res.Output != "flow failed" || string(res.LastScreenshot) != "png" {
		t.Fatalf("result: %+v", res)
	}
	if !strings.HasPrefix(gotDevice, "127.0.0.1:") {
		t.Fatalf("android target = %q", gotDevice)
	}
	if gotReq.Env["USER"] != "qa" || strings.Join(gotFiles, ",") != "sub/login.yaml" {
		t.Fatalf("req %+v files %v (dot-dirs must be skipped)", gotReq, gotFiles)
	}

	// One run per device at a time.
	done := make(chan error, 1)
	go func() {
		_, err := alice.Maestro(ctx, l.ID, tarball, client.MaestroRequest{Env: map[string]string{"BLOCK": "1"}})
		done <- err
	}()
	deadline := time.Now().Add(5 * time.Second)
	for calls.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	_, err = alice.Maestro(ctx, l.ID, tarball, client.MaestroRequest{})
	var se *client.StatusError
	if !errors.As(err, &se) || se.Code != 409 {
		t.Fatalf("concurrent run: %v, want 409", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	// After release the lease is gone.
	alice.Release(ctx, l.ID)
	if _, err := alice.Maestro(ctx, l.ID, tarball, client.MaestroRequest{}); err == nil {
		t.Fatal("released lease must be refused")
	}
}
