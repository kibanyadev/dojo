//go:build integration

package server_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/coder/websocket"

	"github.com/kibanyadev/dojo/internal/catalog"
	"github.com/kibanyadev/dojo/internal/server"
)

// The browser terminal through the edge, on a real lab (design 3.12, R23, R40; build order row 13): the session
// cookie and the page's Origin open a shell on the real runner, a wrong Origin is refused before any dial, and
// stopping the lab ends the stream with the machine's reason.
func TestTerminalThroughTheEdgeOnARealLab(t *testing.T) {
	us := labFixture(t, "ada")
	tree := fstest.MapFS{
		"support-l1/c/ticket.yaml": {Data: []byte("id: support-l1/c\ntitle: Fix the folder\nrole: support-l1\norder: 1\nest_minutes: 20\ntags: [permissions]\nbrief: b\nhints: [h]\n")},
		"support-l1/c/setup.sh":    {Data: []byte("#!/bin/sh\ntrue\n")},
		"support-l1/c/check.sh":    {Data: []byte("#!/bin/sh\nexit 0\n")},
	}
	b, err := catalog.BuildBundle(tree, "support-l1/c")
	if err != nil {
		t.Fatal(err)
	}
	putBundle(t, b.Data)
	liveLabs(t)
	ada := us["ada"]
	code, m := ada.start("support-l1/c", newKey(t))
	if code != 202 {
		t.Fatalf("start: %d %v", code, m)
	}
	id := labOf(t, m)["id"].(string)
	runner := waitReady(t, id)

	// The web session: a fresh sign-in of the same learner, with the cookie sent as a browser would.
	resp := newBrowser(t).signIn("ada", "", "", false)
	sc := (&browser{}).sessionCookie(resp)
	if sc == nil {
		t.Fatalf("no session cookie: %d", resp.StatusCode)
	}
	wsURL := "ws" + strings.TrimPrefix(edgeURL(t), "http") + "/v1/labs/current/terminal?cols=100&rows=30"
	const origin = "http://localhost:8080" // PUBLIC_ORIGIN of the compose stack
	dial := func(origin string) (*websocket.Conn, *http.Response, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		h := http.Header{"Cookie": {server.SessionCookie + "=" + sc.Value}}
		if origin != "" {
			h.Set("Origin", origin)
		}
		return websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: h})
	}

	for _, bad := range []string{"https://evil.example", "", "http://localhost:8080/"} {
		c, resp, err := dial(bad)
		if err == nil {
			c.CloseNow()
			t.Fatalf("origin %q opened a terminal", bad)
		}
		if resp == nil || resp.StatusCode != http.StatusForbidden {
			t.Fatalf("origin %q: %v %v", bad, resp, err)
		}
	}

	c, _, err := dial(origin)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.CloseNow()
	c.SetReadLimit(1 << 20)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := c.Write(ctx, websocket.MessageBinary, []byte("echo $((40+2))\n")); err != nil {
		t.Fatal(err)
	}
	// The typed line echoes back with the expression; only the shell's answer holds the bare 42 on a line.
	var out strings.Builder
	for !strings.Contains(out.String(), "\r42\r\n") {
		mt, data, err := c.Read(ctx)
		if err != nil {
			t.Fatalf("read after %q: %v", out.String(), err)
		}
		if mt == websocket.MessageBinary {
			out.Write(data)
		}
	}

	// Stopping the lab ends the stream with the machine's reason, not a runner break.
	if code, body := ada.cancel(); code != 202 {
		t.Fatalf("cancel: %d %s", code, body)
	}
	var frame string
	rctx, rcancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer rcancel()
	for {
		mt, data, err := c.Read(rctx)
		if err != nil {
			if websocket.CloseStatus(err) != 4000 {
				t.Fatalf("closed with %v, want 4000; lab row %s", err, machineRow(t, id))
			}
			break
		}
		if mt == websocket.MessageText {
			frame = string(data)
		}
	}
	if !strings.Contains(frame, `"type":"closed"`) {
		t.Errorf("no closed frame before the close, got %q", frame)
	}
	waitDestroyed(t, id, "canceled", runner)
}
