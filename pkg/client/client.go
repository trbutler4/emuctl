// Package client is the Go client for the emuctl API.
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/trbutler4/emuctl/pkg/config"
)

type Client struct {
	Base  string
	Token string
	HTTP  *http.Client

	ssh *sshTarget // set for EMUCTL_URL=ssh://...
	tun tunnels
	err error // bad EMUCTL_URL
}

// FromEnv uses EMUCTL_URL (default http://127.0.0.1:7600) and the token from
// EMUCTL_TOKEN, else the file EMUCTL_TOKEN_FILE, else ~/.config/emuctl/token.
// EMUCTL_URL may be ssh://[user@]host[:port][/api-host:port] to reach a server
// that only listens on loopback through SSH (default API 127.0.0.1:7600).
func FromEnv() *Client {
	base := os.Getenv("EMUCTL_URL")
	if base == "" {
		base = "http://127.0.0.1:7600"
	}
	token := os.Getenv("EMUCTL_TOKEN")
	if token == "" {
		file := os.Getenv("EMUCTL_TOKEN_FILE")
		if file == "" {
			file = filepath.Join(config.ConfigDir(), "token")
		}
		if b, err := os.ReadFile(file); err == nil {
			token = strings.TrimSpace(string(b))
		}
	}
	c := &Client{Base: strings.TrimRight(base, "/"), Token: token,
		HTTP: &http.Client{Timeout: 10 * time.Minute}}
	if strings.HasPrefix(base, "ssh://") {
		t, err := parseSSH(base)
		if err != nil {
			c.err = err
		} else {
			c.ssh = t
		}
	}
	return c
}

type Lease struct {
	ID       string    `json:"id"`
	User     string    `json:"user"`
	Want     string    `json:"want"`
	Device   string    `json:"device"`
	State    string    `json:"state"`
	ClientIP string    `json:"client_ip"`
	Note     string    `json:"note"`
	Position int       `json:"position"`
	Expires  time.Time `json:"expires_at"`
	Platform string    `json:"platform"` // android | ios
	ADB      string    `json:"adb"`
	// Serial: adb serial on Android, simulator UDID (on the server) on iOS.
	Serial string `json:"serial"`
	Ready  bool   `json:"ready"`
}

// IOS reports whether the lease is for an iOS simulator.
func (l Lease) IOS() bool { return l.Platform == "ios" }

type Device struct {
	Name     string    `json:"name"`
	Platform string    `json:"platform"`
	State    string    `json:"state"`
	Serial   string    `json:"serial"`
	ADB      string    `json:"adb"`
	Profile  string    `json:"profile"`
	Since    time.Time `json:"since"`
	Restarts int       `json:"restarts"`
	LastErr  string    `json:"last_error"`
	APK      string    `json:"apk"`
	Holder   *Lease    `json:"holder"`
}

func (c *Client) Do(ctx context.Context, method, path string, body io.Reader, out any) error {
	if c.err != nil {
		return c.err
	}
	if err := c.ensureAPI(ctx); err != nil {
		return err
	}
	c.tun.mu.Lock()
	base := c.Base
	c.tun.mu.Unlock()
	req, err := http.NewRequestWithContext(ctx, method, base+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if resp.StatusCode != 200 {
		var e struct{ Error string }
		json.Unmarshal(b, &e)
		if e.Error == "" {
			e.Error = strings.TrimSpace(string(b))
		}
		return &StatusError{Code: resp.StatusCode, Msg: fmt.Sprintf("%s %s: %s: %s", method, path, resp.Status, e.Error)}
	}
	if out == nil {
		return nil
	}
	if p, ok := out.(*[]byte); ok {
		*p = b
		return nil
	}
	return json.Unmarshal(b, out)
}

func (c *Client) Devices(ctx context.Context) ([]Device, error) {
	var out []Device
	return out, c.Do(ctx, "GET", "/v1/devices", nil, &out)
}

func (c *Client) Queue(ctx context.Context) ([]Lease, error) {
	var out []Lease
	return out, c.Do(ctx, "GET", "/v1/queue", nil, &out)
}

// Request queues for a device. device is a device name, "" for any device,
// or a platform ("ios", "android") for any device of that platform.
func (c *Client) Request(ctx context.Context, device, note string) (Lease, error) {
	req := map[string]string{"device": device, "note": note}
	if device == "ios" || device == "android" {
		req = map[string]string{"platform": device, "note": note}
	}
	b, _ := json.Marshal(req)
	var l Lease
	return l, c.Do(ctx, "POST", "/v1/leases", bytes.NewReader(b), &l)
}

func (c *Client) Get(ctx context.Context, id string, wait time.Duration) (Lease, error) {
	var l Lease
	return l, c.Do(ctx, "GET", "/v1/leases/"+url.PathEscape(id)+"?wait="+wait.String(), nil, &l)
}

func (c *Client) Renew(ctx context.Context, id string) (Lease, error) {
	var l Lease
	return l, c.Do(ctx, "POST", "/v1/leases/"+url.PathEscape(id)+"/renew", nil, &l)
}

func (c *Client) Release(ctx context.Context, id string) error {
	return c.Do(ctx, "DELETE", "/v1/leases/"+url.PathEscape(id), nil, nil)
}

func (c *Client) Install(ctx context.Context, id string, apk io.Reader) (map[string]any, error) {
	var out map[string]any
	return out, c.Do(ctx, "POST", "/v1/leases/"+url.PathEscape(id)+"/install", apk, &out)
}

// StatusError is a non-200 API response.
type StatusError struct {
	Code int
	Msg  string
}

func (e *StatusError) Error() string { return e.Msg }

func hasStatus(err error, code int) bool {
	var se *StatusError
	return errors.As(err, &se) && se.Code == code
}

// APK is a stored APK on the server.
type APK struct {
	Key      string    `json:"key"`
	Bytes    int64     `json:"bytes"`
	LastUsed time.Time `json:"last_used"`
}

var (
	// ErrAPKNotStored is returned by InstallStored when the server lacks the key.
	ErrAPKNotStored = errors.New("apk not stored")
	// ErrAPKExists is returned by PutAPK when the key is already stored.
	ErrAPKExists = errors.New("apk already stored")
)

func (c *Client) APKs(ctx context.Context) ([]APK, error) {
	var out []APK
	return out, c.Do(ctx, "GET", "/v1/apks", nil, &out)
}

// PutAPK uploads an APK under key. Entries are immutable, so an existing key
// returns ErrAPKExists, which callers can usually treat as success.
func (c *Client) PutAPK(ctx context.Context, key string, apk io.Reader) error {
	err := c.Do(ctx, "PUT", "/v1/apks/"+url.PathEscape(key), apk, nil)
	if hasStatus(err, http.StatusConflict) {
		return fmt.Errorf("%w: %v", ErrAPKExists, err)
	}
	return err
}

// InstallStored installs a stored APK on the leased device. The server skips
// the install when the device already has key; installed reports whether adb
// ran.
func (c *Client) InstallStored(ctx context.Context, id, key string) (installed bool, err error) {
	var out struct {
		Installed bool `json:"installed"`
	}
	err = c.Do(ctx, "POST", "/v1/leases/"+url.PathEscape(id)+"/install?apk="+url.QueryEscape(key), nil, &out)
	if hasStatus(err, http.StatusNotFound) {
		return false, fmt.Errorf("%w: %v", ErrAPKNotStored, err)
	}
	return out.Installed, err
}

func (c *Client) Reset(ctx context.Context, id string, wipe bool) (Lease, error) {
	q := ""
	if wipe {
		q = "?wipe=1"
	}
	var l Lease
	return l, c.Do(ctx, "POST", "/v1/leases/"+url.PathEscape(id)+"/reset"+q, nil, &l)
}

// ShellResult is the output of a command run on a leased device.
type ShellResult struct {
	Output   string `json:"output"`
	ExitCode int    `json:"exit_code"`
}

// Shell runs `adb shell CMD` on the leased device, on the server.
func (c *Client) Shell(ctx context.Context, id, cmd string) (ShellResult, error) {
	b, _ := json.Marshal(map[string]string{"command": cmd})
	var out ShellResult
	return out, c.Do(ctx, "POST", "/v1/leases/"+url.PathEscape(id)+"/shell", bytes.NewReader(b), &out)
}

// Screenshot returns a PNG of the leased device's screen. adb screencap
// blanks secure windows (lock prompts); use HostScreenshot to see them.
func (c *Client) Screenshot(ctx context.Context, id string) ([]byte, error) {
	var png []byte
	return png, c.Do(ctx, "GET", "/v1/leases/"+url.PathEscape(id)+"/screenshot", nil, &png)
}

// HostScreenshot captures the emulator display from outside Android, so
// secure windows that Screenshot returns black are visible.
func (c *Client) HostScreenshot(ctx context.Context, id string) ([]byte, error) {
	var png []byte
	return png, c.Do(ctx, "GET", "/v1/leases/"+url.PathEscape(id)+"/screenshot?source=host", nil, &png)
}

// UnlockResult is what POST /v1/leases/{id}/unlock found and did.
type UnlockResult struct {
	Found   []string `json:"found"`
	Actions []string `json:"actions"`
	Focus   string   `json:"focus"`
	Cleared bool     `json:"cleared"`
	Error   string   `json:"error,omitempty"`
}

// Unlock gets the leased device past the lock screen and app credential
// prompts (fingerprint when enrolled, else the configured PIN).
func (c *Client) Unlock(ctx context.Context, id string) (UnlockResult, error) {
	var out UnlockResult
	return out, c.Do(ctx, "POST", "/v1/leases/"+url.PathEscape(id)+"/unlock", nil, &out)
}

// Finger touches the virtual fingerprint sensor with finger id (1 is the one
// emuctl enrolls).
func (c *Client) Finger(ctx context.Context, id string, finger int) error {
	return c.Do(ctx, "POST", fmt.Sprintf("/v1/leases/%s/finger?id=%d", url.PathEscape(id), finger), nil, nil)
}

func (c *Client) Logs(ctx context.Context, device string) (string, error) {
	var out struct{ Log string }
	return out.Log, c.Do(ctx, "GET", "/v1/devices/"+url.PathEscape(device)+"/logs", nil, &out)
}

// Acquire queues and blocks until the lease is active and the device ready.
// progress is called on every queue update.
func (c *Client) Acquire(ctx context.Context, device, note string, progress func(Lease)) (Lease, error) {
	l, err := c.Request(ctx, device, note)
	if err != nil {
		return l, err
	}
	for {
		if progress != nil {
			progress(l)
		}
		switch {
		case l.State == "active" && l.Ready:
			return l, nil
		case l.State != "queued" && l.State != "active":
			return l, fmt.Errorf("lease %s ended while waiting: %s", l.ID, l.State)
		}
		if l.State == "active" {
			// Granted but booting (e.g. after a reset). Keep it alive.
			select {
			case <-ctx.Done():
				c.Release(context.Background(), l.ID)
				return l, ctx.Err()
			case <-time.After(3 * time.Second):
			}
			l, err = c.Renew(ctx, l.ID)
		} else {
			l, err = c.Get(ctx, l.ID, 30*time.Second)
		}
		if err != nil {
			if ctx.Err() != nil {
				c.Release(context.Background(), l.ID)
				return l, ctx.Err()
			}
			return l, err
		}
	}
}

// WaitReady renews until the leased device is booted again (after a reset).
func (c *Client) WaitReady(ctx context.Context, id string) (Lease, error) {
	time.Sleep(2 * time.Second) // let the reset take the device down first
	for {
		l, err := c.Renew(ctx, id)
		if err != nil || l.Ready {
			return l, err
		}
		select {
		case <-ctx.Done():
			return l, ctx.Err()
		case <-time.After(3 * time.Second):
		}
	}
}

// Heartbeat renews a lease every interval until ctx ends. It returns an
// error if the lease is lost.
func (c *Client) Heartbeat(ctx context.Context, id string, every time.Duration) error {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			l, err := c.Renew(ctx, id)
			if ctx.Err() != nil {
				return nil
			}
			if err != nil {
				return err
			}
			if l.State != "active" {
				return errors.New("lease lost: " + l.State)
			}
		}
	}
}
