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

// terminal serves GET /v1/labs/current/terminal (design 3.12, R23, R40). The order of checks is the design's:
// authentication, a suspended learner, Origin, the budget, the query, the active row, the runner dial, the upgrade.
func (l *Labs) terminal(w http.ResponseWriter, r *http.Request) {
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
	case l.Origin == "" || r.Header.Get("Origin") != l.Origin || !sameSite(r.Header.Get("Sec-Fetch-Site")):
		writeError(w, http.StatusForbidden, "csrf_rejected")
		return
	}
	if l.termLimit != nil {
		if ok, retry := l.termLimit.Allow("learner:" + p.learner.String()); !ok {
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
	if l.Terminals == nil || l.Reader == nil {
		writeError(w, http.StatusNotFound, "not_found")
		return
	}
	row, found, err := l.Reader.CurrentLab(r.Context(), p.learner)
	switch {
	case err != nil:
		slog.Error("terminal: reading the lab failed", "error", err)
		writeError(w, http.StatusInternalServerError, "server_error")
		return
	case !found || row.State == "destroyed" || row.State == "failed":
		writeError(w, http.StatusNotFound, "not_found")
		return
	case (row.State != "ready" && row.State != "running") || !row.RunnerID.Valid:
		writeError(w, http.StatusConflict, "lab_not_ready")
		return
	}
	up, err := l.Terminals.Terminal(r.Context(), uuidText(row.RunnerID), cols, rows)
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
	l.relay(r.Context(), c, up, p.learner, row.ID)
}

// sameSite accepts what a browser sends for a same-origin handshake, or nothing at all.
func sameSite(v string) bool { return v == "" || v == "same-origin" }

// relay copies frames both ways until either side ends, then closes both and returns once every goroutine is done.
func (l *Labs) relay(parent context.Context, client, up *websocket.Conn, learner, lab pgtype.UUID) {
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
	run(func() { l.runnerToClient(ctx, client, up, learner, lab) })
	run(func() { pingLoop(ctx, client) })
	run(func() { l.watchLab(ctx, client, learner, lab) })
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

func (l *Labs) runnerToClient(ctx context.Context, client, up *websocket.Conn, learner, lab pgtype.UUID) {
	for {
		t, b, err := up.Read(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return // the client side ended first
			}
			l.endClient(ctx, client, err, learner, lab)
			return
		}
		if writeWithin(ctx, client, t, b) != nil {
			return
		}
	}
}

// endClient closes the client after the runner stream ended: a shell exit as 1000, a protocol error as 4001, and
// anything else as the machine's end when the row says so (4000 with its reason), else 4002 (design 3.12).
func (l *Labs) endClient(ctx context.Context, client *websocket.Conn, err error, learner, lab pgtype.UUID) {
	switch websocket.CloseStatus(err) {
	case websocket.StatusNormalClosure:
		_ = client.Close(websocket.StatusNormalClosure, "")
		return
	case 4001:
		_ = client.Close(4001, "protocol")
		return
	}
	if !l.closeIfEnded(ctx, client, learner, lab) {
		_ = client.Close(4002, "runner")
	}
}

// closeIfEnded sends the `closed` frame and closes 4000 when the lab's row says the machine is ending or gone.
func (l *Labs) closeIfEnded(ctx context.Context, client *websocket.Conn, learner, lab pgtype.UUID) bool {
	reason := l.endedReason(ctx, learner, lab)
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

// watchLab closes the client when the lab ends while the runner stream is still open: a destroyed container
// leaves its SSH connection silent, not closed, so the stream alone may take minutes to notice.
func (l *Labs) watchLab(ctx context.Context, client *websocket.Conn, learner, lab pgtype.UUID) {
	t := time.NewTicker(termWatchEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if l.closeIfEnded(ctx, client, learner, lab) {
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
