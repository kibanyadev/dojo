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

// runnerCall sends one request to the real runner over mutual TLS, from a throwaway container on the runner
// network (the runner publishes no port), and returns the HTTP status.
func runnerCall(t *testing.T, method, path, body string) string {
	t.Helper()
	_, code := runnerBody(t, method, path, body)
	return code
}

// runnerBody is runnerCall that also returns the answer's body.
func runnerBody(t *testing.T, method, path, body string) (string, string) {
	t.Helper()
	proj := composeProject(t)
	img := sh(t, "docker", "inspect", "--format", "{{.Config.Image}}", proj+"-s3-init-1")
	args := []string{"run", "--rm", "--network", proj + "_runner", "--user", "65532", "-v", proj + "_runner-tls-api:/tls:ro",
		"--label", "dojo.scope=" + proj, "--entrypoint", "curl", img, "-sS", "-w", "\n%{http_code}", "--max-time", "30", "--tlsv1.3",
		"--cacert", "/tls/ca.pem", "--cert", "/tls/api.pem", "--key", "/tls/api-key.pem", "-X", method}
	if body != "" {
		args = append(args, "-H", "Content-Type: application/json", "-d", body)
	}
	out := sh(t, "docker", append(args, "https://runner:8443"+path)...)
	i := strings.LastIndex(out, "\n") // sh trims, so an empty body leaves the code alone
	return out[:i+1], out[i+1:]
}

// R56: disconnect closes the gateway's SSH connections and the browser terminal of a machine, and with
// learner.pub emptied a new SSH connection is refused.
func TestRunnerDisconnectClosesEveryConnection(t *testing.T) {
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
	signer, authorized := newSigner(t)
	code, m := us["ada"].start("support-l1/c", authorized)
	if code != 202 {
		t.Fatalf("start: %d %v", code, m)
	}
	id := labOf(t, m)["id"].(string)
	rid := waitReady(t, id)

	// One SSH session through the gateway, running a command that never ends on its own.
	cl, err := gatewayClient(t, rid, signer)
	if err != nil {
		t.Fatalf("dial with the learner key: %v", err)
	}
	defer cl.Close()
	sess, err := cl.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	sshDone := make(chan error, 1)
	if err := sess.Start("sleep 600"); err != nil {
		t.Fatal(err)
	}
	go func() { sshDone <- sess.Wait() }()

	// One browser terminal through the edge.
	resp := newBrowser(t).signIn("ada", "", "", false)
	sc := (&browser{}).sessionCookie(resp)
	if sc == nil {
		t.Fatalf("no session cookie: %d", resp.StatusCode)
	}
	wsURL := "ws" + strings.TrimPrefix(edgeURL(t), "http") + "/v1/labs/current/terminal?cols=100&rows=30"
	dctx, dcancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer dcancel()
	ws, _, err := websocket.Dial(dctx, wsURL, &websocket.DialOptions{HTTPHeader: http.Header{
		"Cookie": {server.SessionCookie + "=" + sc.Value}, "Origin": {"http://localhost:8080"}}})
	if err != nil {
		t.Fatalf("terminal dial: %v", err)
	}
	defer ws.CloseNow()
	ws.SetReadLimit(1 << 20)

	// Both are open and counted by the runner before the route is called.
	eventually(t, 30*time.Second, "two sessions on the runner", func() bool {
		out, _ := runnerBody(t, "GET", "/v1/sessions", "")
		return strings.Contains(out, `"id":"`+rid+`","sessions":2`)
	})

	// R56: empty learner.pub, then disconnect.
	if got := runnerCall(t, "PUT", "/v1/machines/"+rid+"/keys", `{"keys":[]}`); got != "204" {
		t.Fatalf("empty keys = %s", got)
	}
	if got := runnerCall(t, "POST", "/v1/machines/"+rid+"/disconnect", ""); got != "204" {
		t.Fatalf("disconnect = %s", got)
	}
	select {
	case <-sshDone:
	case <-time.After(15 * time.Second):
		t.Fatal("the SSH session stayed open after disconnect")
	}
	rctx, rcancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer rcancel()
	for {
		if _, _, err := ws.Read(rctx); err != nil {
			if websocket.CloseStatus(err) == -1 {
				t.Fatalf("terminal ended without a close frame: %v", err)
			}
			break
		}
	}

	// Both streams are observed closed above, so this one finds none open.
	if got := runnerCall(t, "POST", "/v1/machines/"+rid+"/disconnect", ""); got != "204" { // none left: still 204
		t.Fatalf("second disconnect = %s", got)
	}
	if got := runnerCall(t, "POST", "/v1/machines/00000000-0000-4000-8000-000000000000/disconnect", ""); got != "404" {
		t.Fatalf("unknown machine = %s", got)
	}

	// The machine still runs, and a new SSH connection with the emptied key is refused.
	if !hasContainer(t, rid) {
		t.Fatal("disconnect removed the machine")
	}
	if c2, err := gatewayClient(t, rid, signer); err == nil {
		c2.Close()
		t.Fatal("a new SSH connection was accepted with an empty learner.pub")
	} else if !strings.Contains(err.Error(), "unable to authenticate") {
		t.Fatalf("new connection: %v, want a refusal to authenticate", err)
	}
}
