package server

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kibanyadev/dojo/internal/runnerapi"
	"github.com/kibanyadev/dojo/internal/server/repo"
)

const (
	terminalPath    = labsPath + "/current/terminal"
	maxInputFrame   = 16 << 10
	termReadLimit   = 64 << 10
	termWriteWithin = 10 * time.Second
	termEndedLookup = 5 * time.Second

	// Terminal opens per learner (design 3.12): 10 a minute.
	terminalBurst = 10
	terminalPer   = time.Minute
)

// Variables so tests can shorten them: a ping every 30 s, closed after 75 s without a pong (3.12).
var (
	termPingEvery  = 30 * time.Second
	termPongWithin = 45 * time.Second
	termWatchEvery = 3 * time.Second
)

// TerminalDialer opens the runner's terminal stream for a machine (runnerapi.Client.Terminal).
type TerminalDialer interface {
	Terminal(ctx context.Context, id string, cols, rows int) (*websocket.Conn, error)
}

// endReasons maps a row's end_reason to the reason of the `closed` frame (3.12): the learner's own stop is
// `canceled` in the row and `stopped` on the wire, and any other end_reason reads as "ended".
var endReasons = map[string]string{"stopped": "stopped", "canceled": "stopped", "idle": "idle", "quota": "quota",
	"expired": "expired", "suspended": "suspended", "lost": "lost"}

type termResize struct {
	Type string `json:"type"`
	Cols int    `json:"cols"`
	Rows int    `json:"rows"`
}

func termSizeOK(cols, rows int) bool { return cols >= 10 && cols <= 500 && rows >= 5 && rows <= 200 }

// termTarget is the machine a terminal opens and how the page learns that it ended: ended returns the reason of the
// `closed` frame, or "" while the machine is still the learner's.
type termTarget struct {
	runnerID string
	ended    func(ctx context.Context) string
}

// termFinder resolves the caller's machine; a non-zero status is the refusal to write.
type termFinder func(ctx context.Context, p principal) (t termTarget, status int, code string)

// termConfig is what a terminal route needs besides its finder.
type termConfig struct {
	terminals TerminalDialer
	origin    string
	limit     Limiter
}

// terminal serves GET /v1/labs/current/terminal (design 3.12, R23, R40).
func (l *Labs) terminal(w http.ResponseWriter, r *http.Request) {
	serveTerminal(w, r, termConfig{terminals: l.Terminals, origin: l.Origin, limit: l.termLimit}, l.findTerminal)
}

func (l *Labs) findTerminal(ctx context.Context, p principal) (termTarget, int, string) {
	if l.Reader == nil {
		return termTarget{}, http.StatusNotFound, "not_found"
	}
	row, found, err := l.Reader.CurrentLab(ctx, p.learner)
	switch {
	case err != nil:
		slog.Error("terminal: reading the lab failed", "error", err)
		return termTarget{}, http.StatusInternalServerError, "server_error"
	case !found || row.State == "destroyed" || row.State == "failed":
		return termTarget{}, http.StatusNotFound, "not_found"
	case (row.State != "ready" && row.State != "running") || !row.RunnerID.Valid:
		return termTarget{}, http.StatusConflict, "lab_not_ready"
	}
	lab := row.ID
	return termTarget{runnerID: uuidText(row.RunnerID), ended: func(ctx context.Context) string { return l.endedReason(ctx, p.learner, lab) }}, 0, ""
}

// serveTerminal is the order of checks of 3.12 for any terminal: authentication, a suspended learner, Origin, the
// budget, the query, the machine, the runner dial, the upgrade.
func serveTerminal(w http.ResponseWriter, r *http.Request, cfg termConfig, find termFinder) {
	w.Header().Set("Cache-Control", "no-store")
	p, ok := principalOf(r.Context())
	switch {
	case !ok:
		writeError(w, http.StatusUnauthorized, "unauthenticated")
		return
	case p.bearer:
		writeError(w, http.StatusForbidden, "forbidden")
		return
	case p.suspended:
		writeError(w, http.StatusForbidden, "account_suspended")
		return
	case cfg.origin == "" || r.Header.Get("Origin") != cfg.origin || !sameSite(r.Header.Get("Sec-Fetch-Site")):
		writeError(w, http.StatusForbidden, "csrf_rejected")
		return
	}
	if cfg.limit != nil {
		if ok, retry := cfg.limit.Allow("learner:" + p.learner.String()); !ok {
			w.Header().Set("Retry-After", strconv.Itoa(max(1, int(retry.Seconds()+0.999))))
			writeError(w, http.StatusTooManyRequests, "rate_limited")
			return
		}
	}
	q := r.URL.Query()
	cols, cerr := strconv.Atoi(q.Get("cols"))
	rows, rerr := strconv.Atoi(q.Get("rows"))
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") || cerr != nil || rerr != nil || !termSizeOK(cols, rows) {
		writeError(w, http.StatusBadRequest, "bad_request")
		return
	}
	if cfg.terminals == nil {
		writeError(w, http.StatusNotFound, "not_found")
		return
	}
	target, status, code := find(r.Context(), p)
	if status != 0 {
		writeError(w, status, code)
		return
	}
	up, err := cfg.terminals.Terminal(r.Context(), target.runnerID, cols, rows)
	switch {
	case errors.Is(err, runnerapi.ErrFull):
		writeError(w, http.StatusServiceUnavailable, "terminal_full")
		return
	case err != nil:
		if r.Context().Err() == nil {
			slog.Warn("terminal: runner dial failed", "error", err)
			writeError(w, http.StatusBadGateway, "runner_unavailable")
		}
		return
	}
	defer func() { _ = up.CloseNow() }()
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Time{}) // the server's timeouts must not cut the stream
	_ = rc.SetWriteDeadline(time.Time{})
	// Origin was checked above against PUBLIC_ORIGIN, which is the CSRF check (R40); the library's own
	// Origin-to-Host comparison would refuse a proxy that rewrites Host.
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true, CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		return // Accept has written the refusal
	}
	defer func() { _ = c.CloseNow() }()
	c.SetReadLimit(termReadLimit)
	ended := target.ended
	if p.live != nil {
		ended = func(ctx context.Context) string {
			if !p.live(context.WithoutCancel(ctx)) {
				return "signed_out"
			}
			return target.ended(ctx)
		}
	}
	relay(r.Context(), c, up, ended)
}

// sameSite accepts what a browser sends for a same-origin handshake, or nothing at all.
func sameSite(v string) bool { return v == "" || v == "same-origin" }

// relay copies frames both ways until either side ends, then closes both and returns once every goroutine is done.
func relay(parent context.Context, client, up *websocket.Conn, ended func(context.Context) string) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	var wg sync.WaitGroup
	run := func(f func()) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer cancel()
			f()
		}()
	}
	run(func() { clientToRunner(ctx, client, up) })
	run(func() { runnerToClient(ctx, client, up, ended) })
	run(func() { pingLoop(ctx, client) })
	run(func() { watchEnd(ctx, client, ended) })
	wg.Wait()
}

func writeWithin(ctx context.Context, c *websocket.Conn, t websocket.MessageType, b []byte) error {
	ctx, cancel := context.WithTimeout(ctx, termWriteWithin)
	defer cancel()
	return c.Write(ctx, t, b)
}

func clientToRunner(ctx context.Context, client, up *websocket.Conn) {
	for {
		t, b, err := client.Read(ctx)
		if err != nil {
			if ctx.Err() == nil {
				_ = up.Close(websocket.StatusNormalClosure, "")
			}
			return
		}
		if !validClientFrame(t, b) {
			_ = client.Close(4001, "protocol")
			return
		}
		if writeWithin(ctx, up, t, b) != nil {
			return
		}
	}
}

// validClientFrame holds the client to the frames of 3.12: input up to 16 KiB, or a resize within bounds.
func validClientFrame(t websocket.MessageType, b []byte) bool {
	if t == websocket.MessageBinary {
		return len(b) <= maxInputFrame
	}
	var m termResize
	return json.Unmarshal(b, &m) == nil && m.Type == "resize" && termSizeOK(m.Cols, m.Rows)
}

func runnerToClient(ctx context.Context, client, up *websocket.Conn, ended func(context.Context) string) {
	for {
		t, b, err := up.Read(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return // the client side ended first
			}
			endClient(ctx, client, err, ended)
			return
		}
		if writeWithin(ctx, client, t, b) != nil {
			return
		}
	}
}

// endClient closes the client after the runner stream ended: a shell exit as 1000, a protocol error as 4001, and
// anything else as the machine's end when the row says so (4000 with its reason), else 4002 (design 3.12).
func endClient(ctx context.Context, client *websocket.Conn, err error, ended func(context.Context) string) {
	switch websocket.CloseStatus(err) {
	case websocket.StatusNormalClosure:
		_ = client.Close(websocket.StatusNormalClosure, "")
		return
	case 4001:
		_ = client.Close(4001, "protocol")
		return
	}
	if !closeIfEnded(ctx, client, ended) {
		_ = client.Close(4002, "runner")
	}
}

// closeIfEnded sends the `closed` frame and closes 4000 when the lab's row says the machine is ending or gone.
func closeIfEnded(ctx context.Context, client *websocket.Conn, ended func(context.Context) string) bool {
	reason := ended(ctx)
	if reason == "" {
		return false
	}
	b, _ := json.Marshal(struct {
		Type   string `json:"type"`
		Reason string `json:"reason"`
	}{"closed", reason})
	_ = writeWithin(ctx, client, websocket.MessageText, b)
	_ = client.Close(4000, reason)
	return true
}

// watchEnd closes the client when the machine ends while the runner stream is still open: a destroyed container
// leaves its SSH connection silent, not closed, so the stream alone may take minutes to notice.
func watchEnd(ctx context.Context, client *websocket.Conn, ended func(context.Context) string) {
	t := time.NewTicker(termWatchEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if closeIfEnded(ctx, client, ended) {
				return
			}
		}
	}
}

// endedReason is why the lab is stopping or ended, else "". A different current lab means this one is over.
func (l *Labs) endedReason(ctx context.Context, learner, lab pgtype.UUID) string {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), termEndedLookup)
	defer cancel()
	row, found, err := l.Reader.CurrentLab(ctx, learner)
	switch {
	case err != nil:
		return ""
	case !found, row.ID != lab:
		return "ended"
	case !endedState(row):
		return ""
	}
	if r, ok := endReasons[row.EndReason.String]; ok {
		return r
	}
	return "ended"
}

func endedState(row repo.GetLabViewRow) bool {
	return (row.State == "stopping" || row.State == "destroyed" || row.State == "failed") && row.EndReason.Valid
}

// pingLoop keeps the ALB's idle timeout away and drops a client that stops answering.
func pingLoop(ctx context.Context, c *websocket.Conn) {
	t := time.NewTicker(termPingEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			pctx, cancel := context.WithTimeout(ctx, termPongWithin)
			err := c.Ping(pctx)
			cancel()
			if err != nil {
				return
			}
		}
	}
}
