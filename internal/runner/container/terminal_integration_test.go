//go:build integration

package container

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"

	"github.com/kibanyadev/dojo/internal/runner/activity"
	"github.com/kibanyadev/dojo/internal/runner/backend"
	"github.com/kibanyadev/dojo/internal/runner/control"
	"github.com/kibanyadev/dojo/internal/runner/docker"
	"github.com/kibanyadev/dojo/internal/runner/routes"
)

func TestTerminal(t *testing.T) {
	if os.Getenv(insideEnv) != "" {
		t.Skip("runs inside the throwaway runner container")
	}
	runInsideRunner(t, "TestTerminalInsideRunner", 10*time.Minute)
}

// readUntil reads output frames until the buffer holds want.
func readUntil(t *testing.T, ctx context.Context, c *websocket.Conn, want string) string {
	t.Helper()
	var buf bytes.Buffer
	for !strings.Contains(buf.String(), want) {
		typ, data, err := c.Read(ctx)
		if err != nil {
			t.Fatalf("waiting for %q, got %q: %v", want, buf.String(), err)
		}
		if typ == websocket.MessageBinary {
			buf.Write(data)
		}
	}
	return buf.String()
}

// TestTerminalInsideRunner serves the real terminal route over a real machine: an echo round trip, a
// resize the shell sees, input counted as activity and the limit of four connections.
func TestTerminalInsideRunner(t *testing.T) {
	if os.Getenv(insideEnv) == "" {
		t.Skip("runs only inside TestTerminal's container")
	}
	scope := os.Getenv("DOJO_SCOPE")
	self, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	key, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	seed := make([]byte, control.SeedSize)
	_, _ = rand.Read(seed)
	be, err := NewDocker(docker.New("/var/run/docker.sock"), Config{Scope: scope, Image: "dojo-lab:local", Self: self, ControlKey: key, HostSeed: seed})
	if err != nil {
		t.Fatal(err)
	}
	ctl, err := control.NewClient(key, seed)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	id := uuid.New()
	t.Cleanup(func() { _ = be.Destroy(context.Background(), backend.Instance{MachineID: id}) })
	if _, err := be.Create(ctx, backend.Spec{ID: id, Kind: backend.KindLab}); err != nil {
		t.Fatalf("Create: %v", err)
	}

	tr := activity.New(nil)
	srv := httptest.NewServer(routes.New(routes.Config{Name: "container", Backend: be, Scope: scope, Activity: tr,
		Shells: func(ctx context.Context, addr, mid string, cols, rows int) (routes.Shell, error) {
			s, err := ctl.Shell(ctx, addr, mid, cols, rows)
			if err != nil {
				return nil, err
			}
			return s, nil
		}}))
	defer srv.Close()
	url := "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/machines/" + id.String() + "/terminal?cols=80&rows=24"
	dial := func() (*websocket.Conn, error) {
		c, resp, err := websocket.Dial(ctx, url, nil)
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		return c, err
	}

	c, err := dial()
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.CloseNow()
	before := tr.Snapshot()[0].LastActivityAt
	if err := c.Write(ctx, websocket.MessageBinary, []byte("echo $((40+2))\n")); err != nil {
		t.Fatal(err)
	}
	readUntil(t, ctx, c, "42\r\n")
	if !tr.Snapshot()[0].LastActivityAt.After(before) {
		t.Error("input was not counted as activity")
	}
	if err := c.Write(ctx, websocket.MessageText, []byte(`{"type":"resize","cols":132,"rows":43}`)); err != nil {
		t.Fatal(err)
	}
	if err := c.Write(ctx, websocket.MessageBinary, []byte("stty size\n")); err != nil {
		t.Fatal(err)
	}
	readUntil(t, ctx, c, "43 132\r\n")

	extra := []*websocket.Conn{}
	for i := 1; i < routes.MaxSessionsPerMachine; i++ {
		e, err := dial()
		if err != nil {
			t.Fatalf("connection %d: %v", i+1, err)
		}
		extra = append(extra, e)
	}
	if _, err := dial(); err == nil {
		t.Fatal("a fifth connection was accepted")
	}
	for _, e := range extra {
		_ = e.CloseNow()
	}

	if err := c.Write(ctx, websocket.MessageBinary, []byte("exit\n")); err != nil {
		t.Fatal(err)
	}
	for {
		if _, _, err := c.Read(ctx); err != nil {
			if got := websocket.CloseStatus(err); got != websocket.StatusNormalClosure {
				t.Fatalf("close after exit = %d (%v), want 1000", got, err)
			}
			break
		}
	}

	// Destroying the machine ends an open terminal within seconds and frees its slot (R42, 3.12).
	open, err := dial()
	if err != nil {
		t.Fatalf("dial before destroy: %v", err)
	}
	defer open.CloseNow()
	if err := open.Write(ctx, websocket.MessageBinary, []byte("echo up\n")); err != nil {
		t.Fatal(err)
	}
	readUntil(t, ctx, open, "up\r\n")
	req, _ := http.NewRequestWithContext(ctx, http.MethodDelete, srv.URL+"/v1/machines/"+id.String(), nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("destroy = %d", resp.StatusCode)
	}
	rctx, rcancel := context.WithTimeout(ctx, 10*time.Second)
	defer rcancel()
	for {
		if _, _, err := open.Read(rctx); err != nil {
			if got := websocket.CloseStatus(err); got != 4002 {
				t.Fatalf("close after destroy = %d (%v), want 4002 within 10 s", got, err)
			}
			break
		}
	}
	for _, e := range tr.Snapshot() {
		if e.ID == id.String() && e.Sessions != 0 {
			t.Fatalf("sessions after destroy = %d, want 0", e.Sessions)
		}
	}
}
