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
	ErrBadRequest       = errors.New("runner: bad request")              // 400, or refused before sending
	ErrNotFound         = errors.New("runner: no such machine")          // 404
	ErrBackend          = errors.New("runner: backend error")            // 502
	ErrTimeout          = errors.New("runner: timeout")                  // 504, or our own deadline
	ErrUnavailable      = errors.New("runner: unavailable")              // transport failure or an answer outside the contract
	ErrFull             = errors.New("runner: too many connections")     // 409 full (R42)
	ErrKindMismatch     = errors.New("runner: machine has another kind") // 409 kind_mismatch
	ErrResponseTooLarge = errors.New("runner: answer exceeds the limit") // more than MaxResponseBytes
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
)

// Timeouts bound each call. Call, when set, replaces every per-route value (tests).
type Timeouts struct {
	Health, List, Sessions, Dial, Create, Assign, Setup, Keys, Destroy, Disconnect, Call time.Duration
}

// DefaultTimeouts are the runner's own limits (3.11: create 150 s, setup 120 s, keys 15 s) plus a margin,
// so its 504 arrives before our deadline. The design gives none for the rest.
func DefaultTimeouts() Timeouts {
	return Timeouts{Health: 5 * time.Second, List: 15 * time.Second, Sessions: 10 * time.Second, Dial: 10 * time.Second, Create: 160 * time.Second,
		Assign: 15 * time.Second, Setup: 130 * time.Second, Keys: 20 * time.Second, Destroy: 60 * time.Second, Disconnect: 15 * time.Second}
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

// machinePath builds a route from a canonical lower-case UUID, so an id can never alter the path.
func machinePath(id, suffix string) (string, error) {
	if u, err := uuid.Parse(id); err != nil || u.String() != id {
		return "", fmt.Errorf("%w: machine id must be a canonical lower-case UUID", ErrBadRequest)
	}
	return "/v1/machines/" + id + suffix, nil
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
		if resp.StatusCode == http.StatusConflict && conflictCode(raw) == "kind_mismatch" {
			err = ErrKindMismatch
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
