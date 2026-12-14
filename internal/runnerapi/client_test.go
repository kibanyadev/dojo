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

	"github.com/coder/websocket"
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
	in, err := c.Create(ctx, mid, runnerapi.KindLab)
	if err != nil || in.PrivateIP != "10.213.0.3" || in.InstanceID != "i-1" || got != (call{"PUT", "/v1/machines/" + mid, `{"kind":"lab"}`}) {
		t.Fatalf("create: %+v %v %+v", in, err, got)
	}
	if _, err := c.Create(ctx, mid, runnerapi.KindExam); err != nil || got != (call{"PUT", "/v1/machines/" + mid, `{"kind":"exam"}`}) {
		t.Fatalf("create exam: %v %+v", err, got)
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
	if err := c.Disconnect(ctx, mid); err != nil || got != (call{"POST", "/v1/machines/" + mid + "/disconnect", ""}) {
		t.Fatalf("disconnect: %v %+v", err, got)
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
		_, err := c.Create(context.Background(), mid, runnerapi.KindLab)
		if !errors.Is(err, tc.want) {
			t.Errorf("%d %q: %v, want %v", tc.code, tc.body, err, tc.want)
		}
	}
}

func TestCreateKindMismatchIsNotFull(t *testing.T) {
	c := stub(t, func(w http.ResponseWriter, r *http.Request) { reply(w, 409, `{"error":"kind_mismatch"}`) })
	_, err := c.Create(context.Background(), mid, runnerapi.KindExam)
	if !errors.Is(err, runnerapi.ErrKindMismatch) || errors.Is(err, runnerapi.ErrFull) {
		t.Fatalf("kind_mismatch: %v", err)
	}
	c = stub(t, func(w http.ResponseWriter, r *http.Request) { reply(w, 409, `{"error":"full"}`) })
	if _, err := c.Create(context.Background(), mid, runnerapi.KindLab); !errors.Is(err, runnerapi.ErrFull) {
		t.Fatalf("full: %v", err)
	}
}

func TestCreateRefusesAnUnknownKindWithoutSending(t *testing.T) {
	var calls atomic.Int32
	c := stub(t, func(w http.ResponseWriter, r *http.Request) { calls.Add(1) })
	for _, kind := range []string{"", "Lab", "vm"} {
		if _, err := c.Create(context.Background(), mid, kind); !errors.Is(err, runnerapi.ErrBadRequest) {
			t.Errorf("kind %q: %v", kind, err)
		}
	}
	if calls.Load() != 0 {
		t.Fatalf("%d calls for a bad kind", calls.Load())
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
		if err := c.Disconnect(ctx, id); !errors.Is(err, runnerapi.ErrBadRequest) {
			t.Errorf("disconnect %q: %v", id, err)
		}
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
	if _, err := c.Create(context.Background(), mid, runnerapi.KindLab); !errors.Is(err, runnerapi.ErrUnavailable) {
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

func TestSessionsDecodesTheReport(t *testing.T) {
	c := stub(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/sessions" {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		reply(w, 200, `{"machines":[{"id":"`+mid+`","sessions":2,"first_session_at":"2026-12-03T10:00:00Z","last_activity_at":"2026-12-03T10:05:00Z"}]}`)
	})
	ss, err := c.Sessions(context.Background())
	if err != nil || len(ss) != 1 || ss[0].ID != mid || ss[0].Sessions != 2 || ss[0].FirstSessionAt.Minute() != 0 || ss[0].LastActivityAt.Minute() != 5 {
		t.Fatalf("sessions: %+v %v", ss, err)
	}
	down := stub(t, func(w http.ResponseWriter, r *http.Request) { reply(w, 502, `{}`) })
	if _, err := down.Sessions(context.Background()); !errors.Is(err, runnerapi.ErrBackend) {
		t.Fatalf("sessions on 502: %v", err)
	}
}

func TestHealthCarriesTheGatewayHostKey(t *testing.T) {
	c := stub(t, func(w http.ResponseWriter, r *http.Request) {
		reply(w, 200, `{"backend":"container","scope":"dojo","gateway_host_key":"ssh-ed25519 AAAA"}`)
	})
	if h, err := c.Health(context.Background()); err != nil || h.GatewayHostKey != "ssh-ed25519 AAAA" {
		t.Fatalf("health: %+v %v", h, err)
	}
}

func TestTerminalDialsTheStreamOverHTTP1(t *testing.T) {
	var query, proto string
	c := stub(t, func(w http.ResponseWriter, r *http.Request) {
		query, proto = r.URL.Path+"?"+r.URL.RawQuery, r.Proto
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = ws.CloseNow() }()
		_ = ws.Write(r.Context(), websocket.MessageBinary, []byte("hello"))
		_, b, err := ws.Read(r.Context())
		if err == nil {
			_ = ws.Write(r.Context(), websocket.MessageBinary, b)
		}
	})
	ctx := context.Background()
	ws, err := c.Terminal(ctx, mid, 120, 40)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ws.CloseNow() }()
	if _, b, err := ws.Read(ctx); err != nil || string(b) != "hello" {
		t.Fatalf("first frame %q %v", b, err)
	}
	if err := ws.Write(ctx, websocket.MessageBinary, []byte("ls")); err != nil {
		t.Fatal(err)
	}
	if _, b, err := ws.Read(ctx); err != nil || string(b) != "ls" {
		t.Fatalf("echo %q %v", b, err)
	}
	if query != "/v1/machines/"+mid+"/terminal?cols=120&rows=40" || proto != "HTTP/1.1" {
		t.Fatalf("dialed %q over %s", query, proto)
	}
}

func TestTerminalRefusalsAreTypedAndBadInputNeverDials(t *testing.T) {
	for _, tc := range []struct {
		code int
		want error
	}{{404, runnerapi.ErrNotFound}, {409, runnerapi.ErrFull}, {502, runnerapi.ErrBackend}, {400, runnerapi.ErrBadRequest}} {
		c := stub(t, func(w http.ResponseWriter, r *http.Request) { reply(w, tc.code, `{"error":"x"}`) })
		if ws, err := c.Terminal(context.Background(), mid, 80, 24); !errors.Is(err, tc.want) || ws != nil {
			t.Errorf("%d: %v, want %v", tc.code, err, tc.want)
		}
	}
	var dials atomic.Int32
	c := stub(t, func(w http.ResponseWriter, r *http.Request) { dials.Add(1) })
	for _, tc := range []struct {
		id         string
		cols, rows int
	}{{"../x", 80, 24}, {mid, 9, 24}, {mid, 501, 24}, {mid, 80, 4}, {mid, 80, 201}} {
		if _, err := c.Terminal(context.Background(), tc.id, tc.cols, tc.rows); !errors.Is(err, runnerapi.ErrBadRequest) {
			t.Errorf("%+v: %v", tc, err)
		}
	}
	if dials.Load() != 0 {
		t.Fatalf("%d dials for bad input", dials.Load())
	}
}

func TestTerminalDialTimeoutIsTyped(t *testing.T) {
	c := stub(t, func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	c.SetTimeouts(runnerapi.Timeouts{Call: 50 * time.Millisecond})
	if _, err := c.Terminal(context.Background(), mid, 80, 24); !errors.Is(err, runnerapi.ErrTimeout) {
		t.Fatalf("got %v", err)
	}
}

func TestDiskRoutesAndBodies(t *testing.T) {
	type call struct{ method, path, body string }
	var got call
	c := stub(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = call{r.Method, r.URL.Path, string(b)}
		switch {
		case strings.HasSuffix(r.URL.Path, "/detach"):
			reply(w, 200, `{"disk":{"id":"`+mid+`","detached_at":"2026-12-02T03:04:05Z"}}`)
		case strings.HasSuffix(r.URL.Path, "/check"):
			reply(w, 200, `{"version":1,"results":[]}`)
		case r.Method == http.MethodGet:
			reply(w, 200, `{"disks":[{"id":"`+mid+`","detached_at":"2026-12-02T03:04:05Z"}]}`)
		default:
			w.WriteHeader(204)
		}
	})
	ctx := context.Background()
	d, err := c.Detach(ctx, mid)
	if err != nil || d.ID != mid || d.DetachedAt.IsZero() || got != (call{"POST", "/v1/machines/" + mid + "/detach", ""}) {
		t.Fatalf("detach: %+v %v %+v", d, err, got)
	}
	out, err := c.CheckDisk(ctx, mid, []byte(`{"version":1}`))
	if err != nil || string(out) != `{"version":1,"results":[]}` || got != (call{"POST", "/v1/disks/" + mid + "/check", `{"version":1}`}) {
		t.Fatalf("check: %s %v %+v", out, err, got)
	}
	if err := c.DeleteDisk(ctx, mid); err != nil || got != (call{"DELETE", "/v1/disks/" + mid, ""}) {
		t.Fatalf("delete: %v %+v", err, got)
	}
	l, err := c.ListDisks(ctx)
	if err != nil || len(l) != 1 || l[0].ID != mid || got != (call{"GET", "/v1/disks", ""}) {
		t.Fatalf("list: %+v %v %+v", l, err, got)
	}
}

func TestDiskErrorsMapToTypedErrors(t *testing.T) {
	for _, tc := range []struct {
		code int
		body string
		want error
	}{
		{404, `{"error":"not_found"}`, runnerapi.ErrNotFound},
		{409, `{"error":"in_use"}`, runnerapi.ErrInUse},
		{409, `{"error":"kind_mismatch"}`, runnerapi.ErrKindMismatch},
		{502, `{"error":"checker_failed"}`, runnerapi.ErrBackend},
		{504, `{"error":"timeout"}`, runnerapi.ErrTimeout},
	} {
		c := stub(t, func(w http.ResponseWriter, r *http.Request) { reply(w, tc.code, tc.body) })
		ctx := context.Background()
		_, e1 := c.Detach(ctx, mid)
		_, e2 := c.CheckDisk(ctx, mid, []byte(`{}`))
		e3 := c.DeleteDisk(ctx, mid)
		_, e4 := c.ListDisks(ctx)
		for i, err := range []error{e1, e2, e3, e4} {
			if !errors.Is(err, tc.want) {
				t.Errorf("%d %s call %d: %v, want %v", tc.code, tc.body, i, err, tc.want)
			}
		}
	}
	if errors.Is(runnerapi.ErrInUse, runnerapi.ErrFull) {
		t.Fatal("in_use must not read as full")
	}
	c := stub(t, func(w http.ResponseWriter, r *http.Request) { reply(w, 409, `{"error":"in_use"}`) })
	if err := c.DeleteDisk(context.Background(), mid); errors.Is(err, runnerapi.ErrFull) {
		t.Fatalf("in_use read as full: %v", err)
	}
}

func TestDiskCallsAreValidatedBeforeSending(t *testing.T) {
	calls := 0
	c := stub(t, func(w http.ResponseWriter, r *http.Request) { calls++; w.WriteHeader(204) })
	ctx := context.Background()
	for _, id := range []string{"", "../x", strings.ToUpper(mid), mid + "/check", "not-a-uuid"} {
		if _, err := c.Detach(ctx, id); !errors.Is(err, runnerapi.ErrBadRequest) {
			t.Errorf("detach %q: %v", id, err)
		}
		if _, err := c.CheckDisk(ctx, id, []byte(`{}`)); !errors.Is(err, runnerapi.ErrBadRequest) {
			t.Errorf("check %q: %v", id, err)
		}
		if err := c.DeleteDisk(ctx, id); !errors.Is(err, runnerapi.ErrBadRequest) {
			t.Errorf("delete %q: %v", id, err)
		}
	}
	big := []byte(`"` + strings.Repeat("a", runnerapi.MaxCheckSpecBytes) + `"`)
	for name, spec := range map[string][]byte{"empty": nil, "not json": []byte("x"), "over 256 KiB": big} {
		if _, err := c.CheckDisk(ctx, mid, spec); !errors.Is(err, runnerapi.ErrBadRequest) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if calls != 0 {
		t.Fatalf("%d calls reached the runner", calls)
	}
}

func TestCheckAnswerOver16KiBIsRefused(t *testing.T) {
	c := stub(t, func(w http.ResponseWriter, r *http.Request) {
		reply(w, 200, `"`+strings.Repeat("a", runnerapi.MaxAnswerBytes)+`"`)
	})
	if _, err := c.CheckDisk(context.Background(), mid, []byte(`{}`)); !errors.Is(err, runnerapi.ErrResponseTooLarge) {
		t.Fatalf("err = %v", err)
	}
	ok := stub(t, func(w http.ResponseWriter, r *http.Request) {
		reply(w, 200, `"`+strings.Repeat("a", runnerapi.MaxAnswerBytes-2)+`"`)
	})
	if out, err := ok.CheckDisk(context.Background(), mid, []byte(`{}`)); err != nil || len(out) != runnerapi.MaxAnswerBytes {
		t.Fatalf("exactly 16 KiB: %d bytes, %v", len(out), err)
	}
}

func TestDiskCallTimeoutsExceedTheRunners(t *testing.T) {
	d := runnerapi.DefaultTimeouts()
	if d.Detach <= 90*time.Second || d.Check <= 120*time.Second || d.DeleteDisk <= 50*time.Second || d.ListDisks <= 10*time.Second {
		t.Fatalf("%+v", d)
	}
}
