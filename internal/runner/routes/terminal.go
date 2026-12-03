package routes

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// The terminal limits and timers of 3.12.
const (
	MaxSessionsPerMachine = 4        // R42, SSH and terminal together
	MaxInputFrame         = 16 << 10 // one binary frame from the learner
	MaxReadFrame          = 64 << 10
	PingEvery             = 30 * time.Second
	PongWithin            = 75 * time.Second
	TerminalDialTimeout   = 10 * time.Second
	writeTimeout          = 30 * time.Second
	minCols, maxCols      = 10, 500
	minRows, maxRows      = 5, 200
)

// The close codes of 3.12; 4000 (the machine ended) is the API's to send, from the row.
const (
	closeProtocol = websocket.StatusCode(4001)
	closeRunner   = websocket.StatusCode(4002)
)

// Shell is a pty session on a machine; *control.Shell implements it.
type Shell interface {
	io.Reader
	io.Writer
	Resize(cols, rows int) error
	Wait() error // nil when the shell exited, an error when the connection broke
	Close() error
}

// ShellOpener starts a root shell with a pty over the control SSH on the machine's address.
type ShellOpener func(ctx context.Context, addr, machineID string, cols, rows int) (Shell, error)

func size(q map[string][]string) (cols, rows int, ok bool) {
	get := func(k string, lo, hi int) (int, bool) {
		v := q[k]
		if len(v) != 1 {
			return 0, false
		}
		n, err := strconv.Atoi(v[0])
		return n, err == nil && n >= lo && n <= hi
	}
	cols, okc := get("cols", minCols, maxCols)
	rows, okr := get("rows", minRows, maxRows)
	return cols, rows, okc && okr
}

// terminal is GET /v1/machines/{id}/terminal: a WebSocket bridged to a pty shell on the machine (R23, R24).
func (h *handler) terminal(w http.ResponseWriter, r *http.Request) {
	id, ok := machineID(w, r)
	if !ok {
		return
	}
	cols, rows, ok := size(r.URL.Query())
	if !ok || h.Shells == nil || !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		badRequest(w)
		return
	}
	lctx, cancel := context.WithTimeout(r.Context(), ListTimeout)
	inst, ok := h.find(lctx, w, "terminal", id)
	cancel()
	if !ok {
		return
	}
	mid := id.String()
	if !h.Activity.TryOpen(mid, MaxSessionsPerMachine) {
		reply(w, http.StatusConflict, errBody("full"))
		return
	}
	defer h.Activity.Close(mid)
	gone := make(chan struct{})
	var once sync.Once
	defer h.Activity.Attach(mid, func() { once.Do(func() { close(gone) }) })()
	dctx, cancel := context.WithTimeout(r.Context(), TerminalDialTimeout)
	sh, err := h.Shells(dctx, net.JoinHostPort(inst.PrivateIP, "22"), mid, cols, rows)
	cancel()
	if err != nil {
		h.fail(w, "terminal", mid, err)
		return
	}
	defer func() { _ = sh.Close() }()

	// This route is the one stream: the server's deadlines of the other routes would cut it.
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Time{})
	_ = rc.SetWriteDeadline(time.Time{})
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		return // Accept already answered
	}
	ws.SetReadLimit(MaxReadFrame)
	h.bridge(ws, sh, mid, gone)
}

// end is how the input side finished: a close to send, or the zero value when the page went away.
type end struct {
	code   websocket.StatusCode
	reason string
}

var runnerBroke = end{closeRunner, "runner"}

// bridge copies frames both ways until the shell, the connection or the learner ends it.
// gone closes when the machine is destroyed.
func (h *handler) bridge(ws *websocket.Conn, sh Shell, id string, gone <-chan struct{}) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer func() { _ = ws.CloseNow() }()

	outDone := make(chan struct{})
	go func() { // shell output to the page; it counts for nothing (R29)
		defer close(outDone)
		buf := make([]byte, 32<<10)
		for {
			n, err := sh.Read(buf)
			if n > 0 {
				wctx, wcancel := context.WithTimeout(ctx, writeTimeout)
				werr := ws.Write(wctx, websocket.MessageBinary, buf[:n])
				wcancel()
				if werr != nil {
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()
	inDone := make(chan end, 1)
	go func() { inDone <- h.input(ctx, ws, sh, id) }()
	go h.pings(ctx, cancel, ws)

	select {
	case <-outDone:
		if err := sh.Wait(); err != nil {
			h.Log.Warn("terminal stream broke", "machine", id, "error", err)
			_ = ws.Close(closeRunner, "runner")
			return
		}
		_ = ws.Close(websocket.StatusNormalClosure, "exited")
	case e := <-inDone:
		if e.code != 0 {
			_ = ws.Close(e.code, e.reason)
		}
	case <-gone:
		_ = ws.Close(closeRunner, "runner") // the API reads the row and sends 4000 with its reason
	case <-ctx.Done(): // the page stopped answering pings: the caller closes the shell, which frees any stuck write
	}
}

// input relays the page's frames to the shell; the zero end means the page went away.
func (h *handler) input(ctx context.Context, ws *websocket.Conn, sh Shell, id string) end {
	for {
		typ, data, err := ws.Read(ctx)
		if err != nil {
			return end{}
		}
		switch typ {
		case websocket.MessageBinary:
			if len(data) > MaxInputFrame {
				return end{closeProtocol, "protocol"}
			}
			h.Activity.Input(id, len(data))
			if _, err := sh.Write(data); err != nil {
				return runnerBroke
			}
		default:
			var m struct {
				Type string `json:"type"`
				Cols int    `json:"cols"`
				Rows int    `json:"rows"`
			}
			if json.Unmarshal(data, &m) != nil || m.Type != "resize" ||
				m.Cols < minCols || m.Cols > maxCols || m.Rows < minRows || m.Rows > maxRows {
				return end{closeProtocol, "protocol"}
			}
			if err := sh.Resize(m.Cols, m.Rows); err != nil {
				return runnerBroke
			}
		}
	}
}

// pings keeps the stream alive behind the ALB's idle timeout and ends the bridge when the page stops answering.
func (h *handler) pings(ctx context.Context, stop context.CancelFunc, ws *websocket.Conn) {
	every, within := h.PingEvery, h.PongWithin
	if every <= 0 {
		every = PingEvery
	}
	if within <= 0 {
		within = PongWithin
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			pctx, cancel := context.WithTimeout(ctx, within)
			err := ws.Ping(pctx)
			cancel()
			if err != nil && ctx.Err() == nil {
				stop()
				return
			}
		}
	}
}
