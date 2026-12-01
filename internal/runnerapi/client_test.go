package runnerapi_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kibanyadev/dojo/internal/runnerapi"
)

const mid = "0192f3a0-7c1e-7a55-8a41-3b6f0c9d2e11"

// stub serves one handler over TLS and returns a client that trusts its certificate.
func stub(t *testing.T, h http.HandlerFunc) *runnerapi.Client {
	t.Helper()
	srv := httptest.NewUnstartedServer(h)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	c, err := runnerapi.NewClient(srv.URL, &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS13})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func reply(w http.ResponseWriter, code int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = io.WriteString(w, body)
}

func TestNewClientRefusesPlainHTTPAndBadURLs(t *testing.T) {
	for _, u := range []string{"http://runner:8443", "runner:8443", "", "https://", "https://runner:8443/x", "https://u:p@runner:8443", "ftp://runner"} {
		if _, err := runnerapi.NewClient(u, &tls.Config{MinVersion: tls.VersionTLS13}); err == nil {
			t.Errorf("NewClient(%q) accepted", u)
		}
	}
	if _, err := runnerapi.NewClient("https://runner:8443", nil); err == nil {
		t.Error("NewClient without a TLS config accepted")
	}
}

func TestRoutesAndBodies(t *testing.T) {
	type call struct {
		method, path, body string
	}
	var got call
	c := stub(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = call{r.Method, r.URL.Path, string(b)}
		if len(b) > 0 && r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("content type %q", r.Header.Get("Content-Type"))
		}
		switch {
		case r.URL.Path == "/v1/health":
			reply(w, 200, `{"backend":"container","scope":"dojo","cert_expires_at":"2027-02-03T04:05:06Z","future":1}`)
		case r.URL.Path == "/v1/machines":
			reply(w, 200, `{"machines":[{"id":"`+mid+`","instance_id":"i-1","kind":"lab","created_at":"2026-12-01T10:00:00Z"}]}`)
		case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/keys"):
			w.WriteHeader(204)
		case r.Method == http.MethodPut:
			reply(w, 200, `{"id":"`+mid+`","instance_id":"i-1","private_ip":"10.213.0.3","created_at":"2026-12-01T10:00:00Z"}`)
		case strings.HasSuffix(r.URL.Path, "/setup"):
			reply(w, 200, `{"exit_code":3,"output":"boom","duration_ms":42}`)
		default:
			w.WriteHeader(204)
		}
	})
	ctx := context.Background()

	h, err := c.Health(ctx)
	if err != nil || h.Backend != "container" || h.Scope != "dojo" || h.CertExpiresAt == nil || got.method != "GET" {
		t.Fatalf("health: %+v %v %+v", h, err, got)
	}
	ms, err := c.List(ctx)
	if err != nil || len(ms) != 1 || ms[0].ID != mid || ms[0].InstanceID != "i-1" || ms[0].Kind != "lab" || ms[0].CreatedAt.IsZero() {
		t.Fatalf("list: %+v %v", ms, err)
	}
	in, err := c.Create(ctx, mid)
	if err != nil || in.PrivateIP != "10.213.0.3" || in.InstanceID != "i-1" || got != (call{"PUT", "/v1/machines/" + mid, `{"kind":"lab"}`}) {
		t.Fatalf("create: %+v %v %+v", in, err, got)
	}
	if err := c.Assign(ctx, mid, runnerapi.Owner{LearnerID: "l-1", ItemID: "foundations/terminal-01"}); err != nil ||
		got != (call{"POST", "/v1/machines/" + mid + "/assign", `{"learner_id":"l-1","item_id":"foundations/terminal-01"}`}) {
		t.Fatalf("assign: %v %+v", err, got)
	}
	res, err := c.Setup(ctx, mid, []byte("echo hi\n"))
	if err != nil || res.ExitCode != 3 || res.Output != "boom" || res.DurationMS != 42 || got.path != "/v1/machines/"+mid+"/setup" ||
		got.body != `{"script":"`+base64.StdEncoding.EncodeToString([]byte("echo hi\n"))+`"}` {
		t.Fatalf("setup: %+v %v %+v", res, err, got)
	}
	if err := c.SetKeys(ctx, mid, nil); err != nil || got != (call{"PUT", "/v1/machines/" + mid + "/keys", `{"keys":[]}`}) {
		t.Fatalf("empty keys: %v %+v", err, got)
	}
	if err := c.SetKeys(ctx, mid, []string{"ssh-ed25519 AAAA"}); err != nil || got.body != `{"keys":["ssh-ed25519 AAAA"]}` {
		t.Fatalf("one key: %v %+v", err, got)
	}
	if err := c.Destroy(ctx, mid); err != nil || got != (call{"DELETE", "/v1/machines/" + mid, ""}) {
		t.Fatalf("destroy: %v %+v", err, got)
	}
}

func TestErrorsMapToTypedErrors(t *testing.T) {
	for _, tc := range []struct {
		code int
		body string
		want error
	}{
		{400, `{"error":"bad_request"}`, runnerapi.ErrBadRequest},
		{404, `{"error":"not_found"}`, runnerapi.ErrNotFound},
		{502, `{"error":"backend_error"}`, runnerapi.ErrBackend},
		{504, `{"error":"timeout"}`, runnerapi.ErrTimeout},
		{500, `{"error":"x"}`, runnerapi.ErrUnavailable},
		{302, ``, runnerapi.ErrUnavailable},
		{200, `not json`, runnerapi.ErrUnavailable},
	} {
		c := stub(t, func(w http.ResponseWriter, r *http.Request) { reply(w, tc.code, tc.body) })
		_, err := c.Create(context.Background(), mid)
		if !errors.Is(err, tc.want) {
			t.Errorf("%d %q: %v, want %v", tc.code, tc.body, err, tc.want)
		}
	}
}

func TestErrorDetailIsNeverCopiedFromTheRunner(t *testing.T) {
	c := stub(t, func(w http.ResponseWriter, r *http.Request) {
		reply(w, 502, `{"error":"backend_error","detail":"secret path /etc"}`)
	})
	if err := c.Destroy(context.Background(), mid); err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatalf("%v", err)
	}
}

func TestOversizedAnswerIsRefused(t *testing.T) {
	c := stub(t, func(w http.ResponseWriter, r *http.Request) {
		reply(w, 200, `{"exit_code":0,"output":"`+strings.Repeat("a", 2<<20)+`","duration_ms":1}`)
	})
	if _, err := c.Setup(context.Background(), mid, []byte("x")); !errors.Is(err, runnerapi.ErrResponseTooLarge) {
		t.Fatalf("%v", err)
	}
}

func TestIDsAndBodiesAreValidatedBeforeSending(t *testing.T) {
	calls := 0
	c := stub(t, func(w http.ResponseWriter, r *http.Request) { calls++; w.WriteHeader(204) })
	ctx := context.Background()
	for _, id := range []string{"", "../x", strings.ToUpper(mid), mid + "/setup", "not-a-uuid", mid + "?x=1"} {
		if err := c.Destroy(ctx, id); !errors.Is(err, runnerapi.ErrBadRequest) {
			t.Errorf("id %q: %v", id, err)
		}
	}
	if _, err := c.Setup(ctx, mid, make([]byte, runnerapi.MaxScriptBytes+1)); !errors.Is(err, runnerapi.ErrBadRequest) {
		t.Errorf("big script: %v", err)
	}
	if err := c.SetKeys(ctx, mid, []string{"a", "b"}); !errors.Is(err, runnerapi.ErrBadRequest) {
		t.Errorf("two keys: %v", err)
	}
	if calls != 0 {
		t.Fatalf("%d calls reached the runner", calls)
	}
}

func TestOwnDeadlineIsATimeoutAndCancelIsNot(t *testing.T) {
	block := make(chan struct{})
	c := stub(t, func(w http.ResponseWriter, r *http.Request) { <-block })
	t.Cleanup(func() { close(block) })

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.Health(ctx); !errors.Is(err, context.Canceled) || errors.Is(err, runnerapi.ErrTimeout) {
		t.Fatalf("canceled: %v", err)
	}
	c.SetTimeouts(runnerapi.Timeouts{Call: 50 * time.Millisecond})
	if _, err := c.Health(context.Background()); !errors.Is(err, runnerapi.ErrTimeout) {
		t.Fatalf("deadline: %v", err)
	}
}

func TestEveryCallHasAMatchingTimeoutTable(t *testing.T) {
	d := runnerapi.DefaultTimeouts()
	// 3.11: create up to 150 s, setup 120 s, keys 15 s on the runner; ours are longer so its 504 arrives first.
	if d.Create <= 150*time.Second || d.Setup <= 120*time.Second || d.Keys <= 15*time.Second {
		t.Fatalf("%+v", d)
	}
	b, _ := json.Marshal(d.Health > 0 && d.List > 0 && d.Assign > 0 && d.Destroy > 0)
	if string(b) != "true" {
		t.Fatalf("%+v", d)
	}
}

func TestTLS12HandshakeFails(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reply(w, 200, `{"backend":"container","scope":"s"}`)
	}))
	srv.TLS = &tls.Config{MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS12}
	srv.StartTLS()
	defer srv.Close()
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	c, err := runnerapi.NewClient(srv.URL, &tls.Config{RootCAs: pool})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Health(context.Background()); err == nil {
		t.Fatal("a TLS 1.2 handshake succeeded")
	}
}

func TestEndlessAnswerIsCutAtTheLimitPromptly(t *testing.T) {
	var sent atomic.Int64
	c := stub(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		chunk := []byte(strings.Repeat("a", 64<<10))
		for r.Context().Err() == nil && sent.Load() < 1<<30 {
			n, err := w.Write(chunk)
			sent.Add(int64(n))
			if err != nil {
				return
			}
		}
	})
	c.SetTimeouts(runnerapi.Timeouts{Call: 5 * time.Second})
	start := time.Now()
	_, err := c.Setup(context.Background(), mid, []byte("x"))
	if !errors.Is(err, runnerapi.ErrResponseTooLarge) {
		t.Fatalf("%v", err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("took %v", d)
	}
	if n := sent.Load(); n > 64<<20 {
		t.Fatalf("the runner streamed %d bytes before the client hung up", n)
	}
}

func TestRedirectsAreNeverFollowed(t *testing.T) {
	var hits atomic.Int32
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		reply(w, 200, `{"id":"`+mid+`"}`)
	}))
	defer target.Close()
	c := stub(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+r.URL.Path, http.StatusFound)
	})
	if _, err := c.Create(context.Background(), mid); !errors.Is(err, runnerapi.ErrUnavailable) {
		t.Fatalf("%v", err)
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("the redirect target got %d hits", n)
	}
}

func TestNewClientRefusesWeakTLSConfigs(t *testing.T) {
	pool := x509.NewCertPool()
	for name, cfg := range map[string]*tls.Config{
		"InsecureSkipVerify": {RootCAs: pool, InsecureSkipVerify: true}, //nolint:gosec // the point of the test
		"nil RootCAs":        {},
	} {
		if _, err := runnerapi.NewClient("https://runner:8443", cfg); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if _, err := runnerapi.NewClient("https://runner:8443", &tls.Config{RootCAs: pool}); err != nil {
		t.Errorf("a pinned pool is refused: %v", err)
	}
}
