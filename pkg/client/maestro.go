package client

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// MaestroRequest selects what to run. Flows are paths relative to the
// uploaded directory; empty runs all of it.
type MaestroRequest struct {
	Flows          []string          `json:"flows,omitempty"`
	Env            map[string]string `json:"env,omitempty"`
	IncludeTags    []string          `json:"include_tags,omitempty"`
	ExcludeTags    []string          `json:"exclude_tags,omitempty"`
	TimeoutSeconds int               `json:"timeout_seconds,omitempty"`
}

// MaestroResult is the outcome of a run on the server.
type MaestroResult struct {
	ExitCode       int     `json:"exit_code"`
	Passed         bool    `json:"passed"`
	TimedOut       bool    `json:"timed_out"`
	Seconds        float64 `json:"seconds"`
	Output         string  `json:"output"`
	Artifacts      []byte  `json:"artifacts"`       // zip
	LastScreenshot []byte  `json:"last_screenshot"` // PNG
}

// TarFlows packs root (a flow file or a folder of flows) into a .tar.gz,
// skipping dot-directories such as .git and .maestro outputs. It returns the
// archive and the flow path to run inside it ("." for a folder).
func TarFlows(root string) ([]byte, string, error) {
	st, err := os.Stat(root)
	if err != nil {
		return nil, "", err
	}
	base, flow := root, "."
	if !st.IsDir() {
		base, flow = filepath.Dir(root), filepath.Base(root)
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	var total int64
	err = filepath.WalkDir(base, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(base, p)
		if rel == "." {
			return nil
		}
		if d.IsDir() {
			if strings.HasPrefix(d.Name(), ".") || d.Name() == "node_modules" {
				return filepath.SkipDir
			}
			return tw.WriteHeader(&tar.Header{Name: filepath.ToSlash(rel) + "/", Typeflag: tar.TypeDir, Mode: 0o755})
		}
		if !d.Type().IsRegular() {
			return nil // links and devices are refused by the server
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if total += info.Size(); total > 64<<20 {
			return errors.New("flows folder is over 64 MB; point at the flows folder, not the whole repo")
		}
		if err := tw.WriteHeader(&tar.Header{Name: filepath.ToSlash(rel), Typeflag: tar.TypeReg, Mode: 0o644, Size: info.Size()}); err != nil {
			return err
		}
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.Copy(tw, f)
		return err
	})
	if err != nil {
		return nil, "", err
	}
	if err := tw.Close(); err != nil {
		return nil, "", err
	}
	if err := gz.Close(); err != nil {
		return nil, "", err
	}
	return buf.Bytes(), flow, nil
}

// Maestro runs flows (a .tar.gz from TarFlows) on the leased device, on the
// server, and waits for the result. Runs can take far longer than ordinary
// calls, so this ignores the client's default timeout and relies on ctx and
// the server-side run timeout.
func (c *Client) Maestro(ctx context.Context, id string, flows []byte, req MaestroRequest) (MaestroResult, error) {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	rj, _ := json.Marshal(req)
	if err := mw.WriteField("request", string(rj)); err != nil {
		return MaestroResult{}, err
	}
	fw, err := mw.CreateFormFile("flows", "flows.tar.gz")
	if err != nil {
		return MaestroResult{}, err
	}
	fw.Write(flows)
	mw.Close()

	if c.err != nil {
		return MaestroResult{}, c.err
	}
	if err := c.ensureAPI(ctx); err != nil {
		return MaestroResult{}, err
	}
	c.tun.mu.Lock()
	base := c.Base
	c.tun.mu.Unlock()
	hr, err := http.NewRequestWithContext(ctx, "POST", base+"/v1/leases/"+url.PathEscape(id)+"/maestro", &body)
	if err != nil {
		return MaestroResult{}, err
	}
	hr.Header.Set("Authorization", "Bearer "+c.Token)
	hr.Header.Set("Content-Type", mw.FormDataContentType())
	hc := *c.HTTP
	hc.Timeout = 0
	if t := time.Duration(req.TimeoutSeconds) * time.Second; t > 0 {
		hc.Timeout = t + 5*time.Minute
	}
	resp, err := hc.Do(hr)
	if err != nil {
		return MaestroResult{}, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 256<<20))
	if resp.StatusCode != 200 {
		var e struct{ Error string }
		json.Unmarshal(b, &e)
		return MaestroResult{}, &StatusError{Code: resp.StatusCode, Msg: fmt.Sprintf("maestro: %s: %s", resp.Status, e.Error)}
	}
	var res MaestroResult
	return res, json.Unmarshal(b, &res)
}
