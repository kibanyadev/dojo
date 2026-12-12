package runnerapi

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
)

// Typed errors of the runner API (design 3.11). The runner's detail never travels: it is logged there.
var (
	ErrBadRequest       = errors.New("runner: bad request")                     // 400, or refused before sending
	ErrNotFound         = errors.New("runner: no such machine or disk")         // 404
	ErrInUse            = errors.New("runner: the disk's machine still exists") // 409 in_use
	ErrBackend          = errors.New("runner: backend error")                   // 502
	ErrTimeout          = errors.New("runner: timeout")                         // 504, or our own deadline
	ErrUnavailable      = errors.New("runner: unavailable")                     // transport failure or an answer outside the contract
	ErrFull             = errors.New("runner: too many connections")            // 409 full (R42)
	ErrKindMismatch     = errors.New("runner: machine has another kind")        // 409 kind_mismatch
	ErrResponseTooLarge = errors.New("runner: answer exceeds the limit")        // more than MaxResponseBytes
)

// The machine kinds of PUT /v1/machines/{id}.
const (
	KindLab  = "lab"
	KindExam = "exam"
)

const (
	// MaxScriptBytes is the largest setup script the runner accepts once decoded (3.11).
	MaxScriptBytes = 1 << 20
	// MaxResponseBytes bounds every answer we read. The largest honest one is a 16 KiB output tail, JSON-escaped.
	MaxResponseBytes = 1 << 20
	// MaxCheckSpecBytes is the largest check request the runner accepts; MaxAnswerBytes the largest answer it returns (3.14).
	MaxCheckSpecBytes = 256 << 10
	MaxAnswerBytes    = 16 << 10
)

// Timeouts bound each call. Call, when set, replaces every per-route value (tests).
type Timeouts struct {
	Health, List, Sessions, Dial, Create, Assign, Setup, Keys, Destroy, Disconnect, Detach, Check, DeleteDisk, ListDisks, Call time.Duration
}

// DefaultTimeouts are the runner's own limits (3.11: create 150 s, setup 120 s, keys 15 s) plus a margin,
// so its 504 arrives before our deadline. The design gives none for the rest.
func DefaultTimeouts() Timeouts {
	return Timeouts{Health: 5 * time.Second, List: 15 * time.Second, Sessions: 10 * time.Second, Dial: 10 * time.Second, Create: 160 * time.Second,
		Assign: 15 * time.Second, Setup: 130 * time.Second, Keys: 20 * time.Second, Destroy: 60 * time.Second, Disconnect: 15 * time.Second,
		Detach: 100 * time.Second, Check: 130 * time.Second, DeleteDisk: 60 * time.Second, ListDisks: 15 * time.Second}
}

// Client is the API's side of the runner API: one method per route of 3.11, none more.
type Client struct {
	base string
	hc   *http.Client
	ws   *http.Client // HTTP/1.1 only: a WebSocket upgrade does not exist over HTTP/2
	to   Timeouts
}

// NewClient builds a client for an https base URL (scheme and host only). A nil TLS config, or a
// scheme other than https, is refused: the API never talks to the runner in the clear.
func NewClient(baseURL string, cfg *tls.Config) (*Client, error) {
	u, err := url.Parse(baseURL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" {
		return nil, fmt.Errorf("the runner URL must be https://host[:port], got %q", baseURL)
	}
	if cfg == nil {
		return nil, errors.New("the runner client needs a TLS config")
	}
	if cfg.InsecureSkipVerify || cfg.RootCAs == nil {
		return nil, errors.New("the runner TLS config must verify the server against a pinned CA pool")
	}
	cfg = cfg.Clone()
	cfg.MinVersion, cfg.MaxVersion = tls.VersionTLS13, tls.VersionTLS13
	tr := &http.Transport{TLSClientConfig: cfg, ForceAttemptHTTP2: true, MaxIdleConnsPerHost: 4,
		IdleConnTimeout: 90 * time.Second, TLSHandshakeTimeout: 10 * time.Second} // no Proxy: never through an environment proxy
	hc := &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	wcfg := cfg.Clone()
	wcfg.NextProtos = []string{"http/1.1"}
	wtr := &http.Transport{TLSClientConfig: wcfg, IdleConnTimeout: 90 * time.Second, TLSHandshakeTimeout: 10 * time.Second}
	ws := &http.Client{Transport: wtr, CheckRedirect: hc.CheckRedirect}
	return &Client{base: "https://" + u.Host, hc: hc, ws: ws, to: DefaultTimeouts()}, nil
}

// SetTimeouts replaces the call timeouts; zero fields keep the default.
func (c *Client) SetTimeouts(t Timeouts) {
	d := DefaultTimeouts()
	fill := func(v *time.Duration, def time.Duration) {
		if *v == 0 {
			*v = def
		}
	}
	fill(&t.Health, d.Health)
	fill(&t.List, d.List)
	fill(&t.Sessions, d.Sessions)
	fill(&t.Dial, d.Dial)
	fill(&t.Create, d.Create)
	fill(&t.Assign, d.Assign)
	fill(&t.Setup, d.Setup)
	fill(&t.Keys, d.Keys)
	fill(&t.Destroy, d.Destroy)
	fill(&t.Disconnect, d.Disconnect)
	fill(&t.Detach, d.Detach)
	fill(&t.Check, d.Check)
	fill(&t.DeleteDisk, d.DeleteDisk)
	fill(&t.ListDisks, d.ListDisks)
	c.to = t
}

func (c *Client) limit(d time.Duration) time.Duration {
	if c.to.Call > 0 {
		return c.to.Call
	}
	return d
}

// Health is GET /v1/health.
func (c *Client) Health(ctx context.Context) (Health, error) {
	var out Health
	return out, c.do(ctx, c.limit(c.to.Health), http.MethodGet, "/v1/health", nil, http.StatusOK, &out)
}

// List is GET /v1/machines: the runner's scope only.
func (c *Client) List(ctx context.Context) ([]Machine, error) {
	var out struct {
		Machines []Machine `json:"machines"`
	}
	err := c.do(ctx, c.limit(c.to.List), http.MethodGet, "/v1/machines", nil, http.StatusOK, &out)
	return out.Machines, err
}

// Sessions is GET /v1/sessions: the activity the runner has seen, per machine (R30).
func (c *Client) Sessions(ctx context.Context) ([]Session, error) {
	var out struct {
		Machines []Session `json:"machines"`
	}
	err := c.do(ctx, c.limit(c.to.Sessions), http.MethodGet, "/v1/sessions", nil, http.StatusOK, &out)
	return out.Machines, err
}

// Terminal dials GET /v1/machines/{id}/terminal as a WebSocket client. The dial is bounded by the Dial
// timeout; the returned connection lives until the caller closes it (R24). A refusal is a typed error.
func (c *Client) Terminal(ctx context.Context, id string, cols, rows int) (*websocket.Conn, error) {
	p, err := machinePath(id, "/terminal")
	if err != nil {
		return nil, err
	}
	if cols < 10 || cols > 500 || rows < 5 || rows > 200 {
		return nil, fmt.Errorf("%w: terminal size %dx%d is out of bounds", ErrBadRequest, cols, rows)
	}
	dctx, cancel := context.WithTimeout(ctx, c.limit(c.to.Dial))
	defer cancel()
	conn, resp, err := websocket.Dial(dctx, fmt.Sprintf("%s%s?cols=%d&rows=%d", c.base, p, cols, rows),
		&websocket.DialOptions{HTTPClient: c.ws, CompressionMode: websocket.CompressionDisabled})
	if resp != nil && resp.Body != nil {
		defer func() { _ = resp.Body.Close() }()
	}
	if err != nil {
		switch {
		case ctx.Err() != nil:
			return nil, fmt.Errorf("runner GET %s: %w", p, ctx.Err())
		case dctx.Err() != nil:
			return nil, fmt.Errorf("runner GET %s: %w", p, ErrTimeout)
		case resp != nil:
			return nil, fmt.Errorf("runner GET %s: %w (status %d)", p, statusError(resp.StatusCode), resp.StatusCode)
		}
		return nil, fmt.Errorf("runner GET %s: %w: %w", p, ErrUnavailable, err)
	}
	conn.SetReadLimit(64 << 10)
	return conn, nil
}

// Create is PUT /v1/machines/{id}: idempotent by id, answers once the control SSH is up. The kind is fixed
// at create; a repeat with another kind is ErrKindMismatch.
func (c *Client) Create(ctx context.Context, id, kind string) (Instance, error) {
	var out Instance
	p, err := machinePath(id, "")
	if err != nil {
		return out, err
	}
	if kind != KindLab && kind != KindExam {
		return out, fmt.Errorf("%w: machine kind must be lab or exam", ErrBadRequest)
	}
	return out, c.do(ctx, c.limit(c.to.Create), http.MethodPut, p, map[string]string{"kind": kind}, http.StatusOK, &out)
}

// Assign is POST /v1/machines/{id}/assign.
func (c *Client) Assign(ctx context.Context, id string, o Owner) error {
	p, err := machinePath(id, "/assign")
	if err != nil {
		return err
	}
	return c.do(ctx, c.limit(c.to.Assign), http.MethodPost, p, o, http.StatusNoContent, nil)
}

// Setup is POST /v1/machines/{id}/setup. A non-zero exit code is a result, not an error.
func (c *Client) Setup(ctx context.Context, id string, script []byte) (ExecResult, error) {
	var out ExecResult
	p, err := machinePath(id, "/setup")
	if err != nil {
		return out, err
	}
	if len(script) > MaxScriptBytes {
		return out, fmt.Errorf("%w: script is %d bytes, at most %d", ErrBadRequest, len(script), MaxScriptBytes)
	}
	body := map[string]string{"script": base64.StdEncoding.EncodeToString(script)}
	return out, c.do(ctx, c.limit(c.to.Setup), http.MethodPost, p, body, http.StatusOK, &out)
}

// SetKeys is PUT /v1/machines/{id}/keys: no key empties learner.pub, one key replaces it.
func (c *Client) SetKeys(ctx context.Context, id string, keys []string) error {
	p, err := machinePath(id, "/keys")
	if err != nil {
		return err
	}
	if len(keys) > 1 {
		return fmt.Errorf("%w: at most one key", ErrBadRequest)
	}
	if keys == nil {
		keys = []string{}
	}
	return c.do(ctx, c.limit(c.to.Keys), http.MethodPut, p, map[string][]string{"keys": keys}, http.StatusNoContent, nil)
}

// Destroy is DELETE /v1/machines/{id}: 204 also when nothing exists.
func (c *Client) Destroy(ctx context.Context, id string) error {
	p, err := machinePath(id, "")
	if err != nil {
		return err
	}
	return c.do(ctx, c.limit(c.to.Destroy), http.MethodDelete, p, nil, http.StatusNoContent, nil)
}

// Disconnect is POST /v1/machines/{id}/disconnect: 204 once every connection of the machine is closed, also when there
// were none. The runner waits up to 10 s for sessions to close, so the deadline here is longer; a 504 is the caller's
// to retry.
func (c *Client) Disconnect(ctx context.Context, id string) error {
	p, err := machinePath(id, "/disconnect")
	if err != nil {
		return err
	}
	return c.do(ctx, c.limit(c.to.Disconnect), http.MethodPost, p, nil, http.StatusNoContent, nil)
}

// Detach is POST /v1/machines/{id}/detach: the runner stops the exam machine (forced off after 30 s) and detaches
// its disk, also when it is already detached (R71). ErrKindMismatch for a lab, ErrNotFound for an unknown machine.
func (c *Client) Detach(ctx context.Context, id string) (Disk, error) {
	var out Detached
	p, err := machinePath(id, "/detach")
	if err != nil {
		return out.Disk, err
	}
	return out.Disk, c.do(ctx, c.limit(c.to.Detach), http.MethodPost, p, nil, http.StatusOK, &out)
}

// CheckDisk is POST /v1/disks/{id}/check: spec is the checks.Request JSON, and the answer is dojo-check's output as it
// printed it, at most MaxAnswerBytes, for the caller to parse and trust nothing in.
func (c *Client) CheckDisk(ctx context.Context, id string, spec []byte) ([]byte, error) {
	p, err := diskPath(id)
	if err != nil {
		return nil, err
	}
	if len(spec) == 0 || len(spec) > MaxCheckSpecBytes || !json.Valid(spec) {
		return nil, fmt.Errorf("%w: check request must be JSON of at most %d bytes", ErrBadRequest, MaxCheckSpecBytes)
	}
	var out json.RawMessage
	if err := c.do(ctx, c.limit(c.to.Check), http.MethodPost, p+"/check", json.RawMessage(spec), http.StatusOK, &out); err != nil {
		return nil, err
	}
	if len(out) > MaxAnswerBytes {
		return nil, fmt.Errorf("runner POST %s/check: %w", p, ErrResponseTooLarge)
	}
	return out, nil
}

// DeleteDisk is DELETE /v1/disks/{id}: 204 also when nothing was left; ErrInUse while the machine still exists.
func (c *Client) DeleteDisk(ctx context.Context, id string) error {
	p, err := diskPath(id)
	if err != nil {
		return err
	}
	return c.do(ctx, c.limit(c.to.DeleteDisk), http.MethodDelete, p, nil, http.StatusNoContent, nil)
}

// ListDisks is GET /v1/disks: every detached disk of the runner's scope, for the orphan sweep (R82).
func (c *Client) ListDisks(ctx context.Context) ([]Disk, error) {
	var out struct {
		Disks []Disk `json:"disks"`
	}
	err := c.do(ctx, c.limit(c.to.ListDisks), http.MethodGet, "/v1/disks", nil, http.StatusOK, &out)
	return out.Disks, err
}

// machinePath builds a route from a canonical lower-case UUID, so an id can never alter the path.
func machinePath(id, suffix string) (string, error) { return idPath("/v1/machines/", id, suffix) }

// diskPath is machinePath for a disk, whose id is its machine's.
func diskPath(id string) (string, error) { return idPath("/v1/disks/", id, "") }

func idPath(prefix, id, suffix string) (string, error) {
	if u, err := uuid.Parse(id); err != nil || u.String() != id {
		return "", fmt.Errorf("%w: id must be a canonical lower-case UUID", ErrBadRequest)
	}
	return prefix + id + suffix, nil
}

func (c *Client) do(ctx context.Context, d time.Duration, method, path string, in any, want int, out any) error {
	cctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	fail := func(err error) error {
		switch {
		case ctx.Err() != nil:
			return fmt.Errorf("runner %s %s: %w", method, path, ctx.Err())
		case cctx.Err() != nil:
			return fmt.Errorf("runner %s %s: %w", method, path, ErrTimeout)
		}
		return fmt.Errorf("runner %s %s: %w: %w", method, path, ErrUnavailable, err)
	}
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("runner %s %s: %w", method, path, err)
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(cctx, method, c.base+path, body)
	if err != nil {
		return fmt.Errorf("runner %s %s: %w", method, path, err)
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return fail(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBytes+1))
	if err != nil {
		return fail(err)
	}
	if len(raw) > MaxResponseBytes {
		return fmt.Errorf("runner %s %s: %w", method, path, ErrResponseTooLarge)
	}
	if resp.StatusCode != want {
		err := statusError(resp.StatusCode)
		if resp.StatusCode == http.StatusConflict {
			switch conflictCode(raw) {
			case "kind_mismatch":
				err = ErrKindMismatch
			case "in_use":
				err = ErrInUse
			}
		}
		return fmt.Errorf("runner %s %s: %w (status %d)", method, path, err, resp.StatusCode)
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("runner %s %s: %w: undecodable answer", method, path, ErrUnavailable)
		}
	}
	return nil
}

// conflictCode reads the machine-readable code of a 409; the runner's detail never travels, only this code.
func conflictCode(raw []byte) string {
	var b struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(raw, &b) != nil {
		return ""
	}
	return b.Error
}

func statusError(code int) error {
	switch code {
	case http.StatusBadRequest:
		return ErrBadRequest
	case http.StatusNotFound:
		return ErrNotFound
	case http.StatusConflict:
		return ErrFull
	case http.StatusBadGateway:
		return ErrBackend
	case http.StatusGatewayTimeout:
		return ErrTimeout
	}
	return ErrUnavailable
}
