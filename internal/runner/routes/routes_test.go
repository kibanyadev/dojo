package routes

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kibanyadev/dojo/internal/runner/activity"
	"github.com/kibanyadev/dojo/internal/runner/backend"
	"github.com/kibanyadev/dojo/internal/runner/control"
)

const ed25519Key = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl"

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

func newHandler(f *fakeBackend) http.Handler {
	return New(Config{Name: "container", Backend: f, Scope: "dojo-it", CertExpires: time.Date(2027, 2, 3, 4, 5, 6, 0, time.UTC), GatewayHostKey: "ssh-ed25519 AAAA", Log: quiet})
}

func call(h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func wantCode(t *testing.T, rec *httptest.ResponseRecorder, code int, errCode string) {
	t.Helper()
	if rec.Code != code {
		t.Fatalf("status = %d (%s), want %d", rec.Code, rec.Body.String(), code)
	}
	if errCode != "" && strings.TrimSpace(rec.Body.String()) != `{"error":"`+errCode+`"}` {
		t.Fatalf("body = %s, want error %s", rec.Body.String(), errCode)
	}
	if code != http.StatusNoContent && rec.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("content type = %q", rec.Header().Get("Content-Type"))
	}
}

func TestHealth(t *testing.T) {
	rec := call(newHandler(newFake()), "GET", "/v1/health", "")
	wantCode(t, rec, 200, "")
	var got map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 4 || got["gateway_host_key"] != "ssh-ed25519 AAAA" || got["backend"] != "container" || got["scope"] != "dojo-it" || got["cert_expires_at"] != "2027-02-03T04:05:06Z" {
		t.Fatalf("body = %v", got)
	}
}

func TestHealthOnlyServesNoMachineRoute(t *testing.T) {
	h := HealthOnly(Config{Name: "container", Backend: newFake(), Scope: "s", Log: quiet})
	wantCode(t, call(h, "GET", "/v1/health", ""), 200, "")
	wantCode(t, call(h, "GET", "/v1/machines", ""), 404, "not_found")
	wantCode(t, call(h, "GET", "/v1/sessions", ""), 404, "not_found")
	wantCode(t, call(h, "DELETE", "/v1/machines/"+uuid.NewString(), ""), 404, "not_found")
}

func TestUnknownRouteIsJSON404(t *testing.T) {
	wantCode(t, call(newHandler(newFake()), "GET", "/v1/nothing", ""), 404, "not_found")
}

func TestWrongMethodIsJSON405(t *testing.T) {
	rec := call(newHandler(newFake()), "POST", "/v1/health", "")
	wantCode(t, rec, 405, "method_not_allowed")
	if rec.Header().Get("Allow") == "" {
		t.Fatal("no Allow header")
	}
}

func TestBadIDIsRefusedOnEveryRoute(t *testing.T) {
	f := newFake()
	h := newHandler(f)
	upper := strings.ToUpper(uuid.NewString())
	for _, id := range []string{upper, "not-a-uuid", "%2e%2e", "0123456789abcdef0123456789abcdef", "{" + uuid.NewString() + "}"} {
		for _, r := range []struct{ method, suffix, body string }{
			{"PUT", "", `{"kind":"lab"}`}, {"DELETE", "", ""}, {"POST", "/assign", `{"learner_id":"` + uuid.NewString() + `","item_id":"a/b"}`},
			{"POST", "/setup", `{"script":""}`}, {"PUT", "/keys", `{"keys":[]}`}, {"POST", "/disconnect", ""},
		} {
			rec := call(h, r.method, "/v1/machines/"+id+r.suffix, r.body)
			if rec.Code != 400 {
				t.Errorf("%s %s%s: status %d, want 400", r.method, id, r.suffix, rec.Code)
			}
		}
	}
	if len(f.machines) != 0 || len(f.destroyed) != 0 {
		t.Fatal("the backend was touched")
	}
}

func TestList(t *testing.T) {
	f := newFake()
	h := newHandler(f)
	rec := call(h, "GET", "/v1/machines", "")
	wantCode(t, rec, 200, "")
	if strings.TrimSpace(rec.Body.String()) != `{"machines":[]}` {
		t.Fatalf("empty list = %s", rec.Body.String())
	}
	id := uuid.New()
	f.add(id)
	rec = call(h, "GET", "/v1/machines", "")
	var got struct {
		Machines []map[string]any `json:"machines"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || len(got.Machines) != 1 {
		t.Fatalf("list = %s, %v", rec.Body.String(), err)
	}
	m := got.Machines[0]
	if len(m) != 4 || m["id"] != id.String() || m["instance_id"] != "cid-"+id.String() || m["kind"] != "lab" || m["created_at"] != "2026-12-01T10:00:00Z" {
		t.Fatalf("machine = %v", m)
	}
	f.err = errDocker
	wantCode(t, call(h, "GET", "/v1/machines", ""), 502, "backend_error")
}

func TestCreate(t *testing.T) {
	f := newFake()
	h := newHandler(f)
	id := uuid.NewString()
	first := call(h, "PUT", "/v1/machines/"+id, `{"kind":"lab"}`)
	wantCode(t, first, 200, "")
	var got map[string]any
	if err := json.Unmarshal(first.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 4 || got["id"] != id || got["instance_id"] != "cid-"+id || got["private_ip"] != "10.213.0.3" || got["created_at"] != "2026-12-01T10:00:00Z" {
		t.Fatalf("instance = %v", got)
	}
	if f.left < 149*time.Second || f.left > 150*time.Second {
		t.Fatalf("create deadline = %s, want 150s", f.left)
	}
	again := call(h, "PUT", "/v1/machines/"+id, `{"kind":"lab"}`)
	if again.Body.String() != first.Body.String() || len(f.machines) != 1 {
		t.Fatalf("not idempotent: %s vs %s", again.Body.String(), first.Body.String())
	}
}

func TestCreateErrors(t *testing.T) {
	id := uuid.NewString()
	t.Run("backend failure hides the detail", func(t *testing.T) {
		f := newFake()
		f.err = errDocker
		rec := call(newHandler(f), "PUT", "/v1/machines/"+id, `{"kind":"lab"}`)
		wantCode(t, rec, 502, "backend_error")
		if strings.Contains(rec.Body.String(), "secret") {
			t.Fatal("detail leaked")
		}
	})
	t.Run("deadline is a 504", func(t *testing.T) {
		f := newFake()
		f.err = context.DeadlineExceeded
		wantCode(t, call(newHandler(f), "PUT", "/v1/machines/"+id, `{"kind":"lab"}`), 504, "timeout")
	})
	for name, body := range map[string]string{
		"unknown kind":   `{"kind":"probe"}`,
		"empty kind":     `{"kind":""}`,
		"no kind":        `{}`,
		"empty body":     ``,
		"unknown field":  `{"kind":"lab","extra":1}`,
		"trailing json":  `{"kind":"lab"}{"kind":"lab"}`,
		"not json":       `kind=lab`,
		"wrong type":     `{"kind":1}`,
		"null":           `null`,
		"trailing bytes": `{"kind":"lab"} x`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newFake()
			wantCode(t, call(newHandler(f), "PUT", "/v1/machines/"+id, body), 400, "bad_request")
			if len(f.machines) != 0 {
				t.Fatal("a machine was made")
			}
		})
	}
	t.Run("wrong content type", func(t *testing.T) {
		req := httptest.NewRequest("PUT", "/v1/machines/"+id, strings.NewReader(`{"kind":"lab"}`))
		req.Header.Set("Content-Type", "text/plain")
		rec := httptest.NewRecorder()
		newHandler(newFake()).ServeHTTP(rec, req)
		wantCode(t, rec, 400, "bad_request")
	})
	t.Run("body over 2 MiB", func(t *testing.T) {
		big := `{"kind":"lab","pad":"` + strings.Repeat("a", MaxBody) + `"}`
		wantCode(t, call(newHandler(newFake()), "PUT", "/v1/machines/"+id, big), 400, "bad_request")
	})
}

func TestCreateExam(t *testing.T) {
	f := newFake()
	h := newHandler(f)
	id := uuid.NewString()
	wantCode(t, call(h, "PUT", "/v1/machines/"+id, `{"kind":"exam"}`), 200, "")
	if len(f.created) != 1 || f.created[0] != backend.KindExam {
		t.Fatalf("created kinds = %v, want [exam]", f.created)
	}
	rec := call(h, "GET", "/v1/machines", "")
	wantCode(t, rec, 200, "")
	if !strings.Contains(rec.Body.String(), `"kind":"exam"`) {
		t.Fatalf("list hides the exam machine: %s", rec.Body.String())
	}
}

func TestCreateKindMismatchIs409(t *testing.T) {
	f := newFake()
	f.err = backend.ErrKindMismatch
	wantCode(t, call(newHandler(f), "PUT", "/v1/machines/"+uuid.NewString(), `{"kind":"exam"}`), 409, "kind_mismatch")
}

func TestAssignAttempt(t *testing.T) {
	f := newFake()
	h := newHandler(f)
	id, learner, attempt := uuid.New(), uuid.NewString(), uuid.NewString()
	f.addKind(id, backend.KindExam)
	wantCode(t, call(h, "POST", "/v1/machines/"+id.String()+"/assign", `{"learner_id":"`+learner+`","attempt_id":"`+attempt+`"}`), 204, "")
	if len(f.assigned) != 1 || f.assigned[0] != (backend.Owner{LearnerID: learner, AttemptID: attempt}) {
		t.Fatalf("assigned = %+v", f.assigned)
	}
}

func TestAssignNeedsExactlyOneOwner(t *testing.T) {
	learner, attempt := uuid.NewString(), uuid.NewString()
	for name, body := range map[string]string{
		"both":               `{"learner_id":"` + learner + `","item_id":"role/x","attempt_id":"` + attempt + `"}`,
		"neither":            `{"learner_id":"` + learner + `"}`,
		"empty attempt":      `{"learner_id":"` + learner + `","attempt_id":""}`,
		"attempt not a uuid": `{"learner_id":"` + learner + `","attempt_id":"nope"}`,
		"attempt uppercase":  `{"learner_id":"` + learner + `","attempt_id":"` + strings.ToUpper(attempt) + `"}`,
		"attempt no learner": `{"attempt_id":"` + attempt + `"}`,
		"both, bad item":     `{"learner_id":"` + learner + `","item_id":"ab","attempt_id":"` + attempt + `"}`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newFake()
			id := uuid.New()
			f.addKind(id, backend.KindExam)
			wantCode(t, call(newHandler(f), "POST", "/v1/machines/"+id.String()+"/assign", body), 400, "bad_request")
			if len(f.assigned) != 0 {
				t.Fatal("assigned")
			}
		})
	}
}

func TestDestroyPassesTheListedKind(t *testing.T) {
	f := newFake()
	h := newHandler(f)
	lab, exam, gone := uuid.New(), uuid.New(), uuid.New()
	f.addKind(lab, backend.KindLab)
	f.addKind(exam, backend.KindExam)
	for _, id := range []uuid.UUID{lab, exam, gone} {
		wantCode(t, call(h, "DELETE", "/v1/machines/"+id.String(), ""), 204, "")
	}
	// An id the backend does not list is still destroyed (leftovers), with no kind to claim.
	if want := []string{backend.KindLab, backend.KindExam, ""}; strings.Join(f.destroyedKinds, ",") != strings.Join(want, ",") {
		t.Fatalf("destroy kinds = %q, want %q", f.destroyedKinds, want)
	}
}

func TestAssign(t *testing.T) {
	f := newFake()
	h := newHandler(f)
	id, learner := uuid.New(), uuid.NewString()
	f.add(id)
	rec := call(h, "POST", "/v1/machines/"+id.String()+"/assign", `{"learner_id":"`+learner+`","item_id":"support-l1/perms-03"}`)
	wantCode(t, rec, 204, "")
	if len(f.assigned) != 1 || f.assigned[0] != (backend.Owner{LearnerID: learner, ItemID: "support-l1/perms-03"}) {
		t.Fatalf("assigned = %+v", f.assigned)
	}
	wantCode(t, call(h, "POST", "/v1/machines/"+uuid.NewString()+"/assign", `{"learner_id":"`+learner+`","item_id":"a/b"}`), 404, "not_found")
}

func TestAssignValidation(t *testing.T) {
	learner := uuid.NewString()
	for name, body := range map[string]string{
		"too short":          `{"learner_id":"` + learner + `","item_id":"ab"}`,
		"too long":           `{"learner_id":"` + learner + `","item_id":"` + strings.Repeat("a", 32) + "/" + strings.Repeat("b", 32) + `"}`,
		"uppercase":          `{"learner_id":"` + learner + `","item_id":"Role/ticket"}`,
		"no slash":           `{"learner_id":"` + learner + `","item_id":"ticketonly"}`,
		"empty part":         `{"learner_id":"` + learner + `","item_id":"role//x"}`,
		"leading dash":       `{"learner_id":"` + learner + `","item_id":"-role/x"}`,
		"double dash end":    `{"learner_id":"` + learner + `","item_id":"role/x-"}`,
		"path traversal":     `{"learner_id":"` + learner + `","item_id":"../etc/x"}`,
		"newline":            `{"learner_id":"` + learner + `","item_id":"role/x\n"}`,
		"missing item":       `{"learner_id":"` + learner + `"}`,
		"missing learner":    `{"item_id":"role/x"}`,
		"learner not a uuid": `{"learner_id":"bob","item_id":"role/x"}`,
		"learner uppercase":  `{"learner_id":"` + strings.ToUpper(learner) + `","item_id":"role/x"}`,
		"unknown field":      `{"learner_id":"` + learner + `","item_id":"role/x","x":1}`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newFake()
			id := uuid.New()
			f.add(id)
			wantCode(t, call(newHandler(f), "POST", "/v1/machines/"+id.String()+"/assign", body), 400, "bad_request")
			if len(f.assigned) != 0 {
				t.Fatal("assigned")
			}
		})
	}
	t.Run("64 characters pass", func(t *testing.T) {
		f := newFake()
		id := uuid.New()
		f.add(id)
		item := strings.Repeat("a", 31) + "/" + strings.Repeat("b", 32)
		wantCode(t, call(newHandler(f), "POST", "/v1/machines/"+id.String()+"/assign", `{"learner_id":"`+learner+`","item_id":"`+item+`"}`), 204, "")
	})
}

func setupBody(script string) string {
	return `{"script":"` + base64.StdEncoding.EncodeToString([]byte(script)) + `"}`
}

func TestSetup(t *testing.T) {
	f := newFake()
	h := newHandler(f)
	id := uuid.New()
	f.add(id)
	f.exec = backend.ExecResult{ExitCode: 3, Output: []byte("boom\n"), Duration: 1500 * time.Millisecond}
	rec := call(h, "POST", "/v1/machines/"+id.String()+"/setup", setupBody("echo hi"))
	wantCode(t, rec, 200, "") // a non-zero exit is an answer
	var got map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got["exit_code"] != float64(3) || got["output"] != "boom\n" || got["duration_ms"] != float64(1500) {
		t.Fatalf("result = %v", got)
	}
	if string(f.execReq.Script) != "echo hi" || f.execReq.Timeout != 120*time.Second {
		t.Fatalf("exec = %+v", f.execReq)
	}
	if f.left < 119*time.Second || f.left > 120*time.Second {
		t.Fatalf("setup deadline = %s", f.left)
	}
}

func TestSetupErrors(t *testing.T) {
	id := uuid.New()
	path := "/v1/machines/" + id.String() + "/setup"
	setup := func(t *testing.T, err error) (http.Handler, *fakeBackend) {
		f := newFake()
		f.add(id)
		f.err = err
		return newHandler(f), f
	}
	t.Run("control timeout is a 504", func(t *testing.T) {
		h, _ := setup(t, control.ErrTimeout)
		wantCode(t, call(h, "POST", path, setupBody("sleep 999")), 504, "timeout")
	})
	t.Run("deadline is a 504", func(t *testing.T) {
		h, _ := setup(t, context.DeadlineExceeded)
		wantCode(t, call(h, "POST", path, setupBody("x")), 504, "timeout")
	})
	t.Run("ssh failure is a 502", func(t *testing.T) {
		h, _ := setup(t, errDocker)
		wantCode(t, call(h, "POST", path, setupBody("x")), 502, "backend_error")
	})
	t.Run("unknown machine", func(t *testing.T) {
		wantCode(t, call(newHandler(newFake()), "POST", path, setupBody("x")), 404, "not_found")
	})
	t.Run("bad base64", func(t *testing.T) {
		h, f := setup(t, nil)
		wantCode(t, call(h, "POST", path, `{"script":"!!not base64"}`), 400, "bad_request")
		if f.execReq.Script != nil {
			t.Fatal("ran")
		}
	})
	t.Run("missing script", func(t *testing.T) {
		h, _ := setup(t, nil)
		wantCode(t, call(h, "POST", path, `{}`), 400, "bad_request")
	})
	t.Run("1 MiB passes, one more byte does not", func(t *testing.T) {
		h, f := setup(t, nil)
		wantCode(t, call(h, "POST", path, setupBody(strings.Repeat("a", 1<<20))), 200, "")
		if len(f.execReq.Script) != 1<<20 {
			t.Fatalf("script = %d bytes", len(f.execReq.Script))
		}
		f.execReq = backend.ExecRequest{}
		wantCode(t, call(h, "POST", path, setupBody(strings.Repeat("a", 1<<20+1))), 400, "bad_request")
		if f.execReq.Script != nil {
			t.Fatal("ran an oversized script")
		}
	})
}

func keysBody(keys ...string) string {
	b, _ := json.Marshal(map[string][]string{"keys": append([]string{}, keys...)})
	return string(b)
}

func TestKeys(t *testing.T) {
	f := newFake()
	h := newHandler(f)
	id := uuid.New()
	f.add(id)
	path := "/v1/machines/" + id.String() + "/keys"
	wantCode(t, call(h, "PUT", path, keysBody(ed25519Key+" learner@laptop")), 204, "")
	if len(f.writes) != 1 || f.writes[0] != (write{id.String(), "/usr/local/lib/dojo/learner.pub", ed25519Key + "\n", 0o644}) {
		t.Fatalf("writes = %+v", f.writes)
	}
	if f.left < 14*time.Second || f.left > 15*time.Second {
		t.Fatalf("keys deadline = %s", f.left)
	}
	wantCode(t, call(h, "PUT", path, keysBody()), 204, "") // empties it
	if len(f.writes) != 2 || f.writes[1].data != "" {
		t.Fatalf("empty list wrote %+v", f.writes[1:])
	}
}

func TestKeysErrors(t *testing.T) {
	id := uuid.New()
	path := "/v1/machines/" + id.String() + "/keys"
	for name, body := range map[string]string{
		"options":       keysBody(`command="rm -rf /" ` + ed25519Key),
		"from option":   keysBody(`from="1.2.3.4" ` + ed25519Key),
		"not a key":     keysBody("hello"),
		"two keys":      keysBody(ed25519Key, ed25519Key),
		"newline":       keysBody(ed25519Key + "\nssh-rsa AAAA"),
		"keys missing":  `{}`,
		"keys null":     `{"keys":null}`,
		"keys a string": `{"keys":"x"}`,
		"unknown field": `{"keys":[],"x":1}`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newFake()
			f.add(id)
			wantCode(t, call(newHandler(f), "PUT", path, body), 400, "bad_request")
			if len(f.writes) != 0 {
				t.Fatal("wrote")
			}
		})
	}
	t.Run("unknown machine", func(t *testing.T) {
		wantCode(t, call(newHandler(newFake()), "PUT", path, keysBody()), 404, "not_found")
	})
	t.Run("write failure", func(t *testing.T) {
		f := newFake()
		f.add(id)
		f.err = errDocker
		wantCode(t, call(newHandler(f), "PUT", path, keysBody(ed25519Key)), 502, "backend_error")
	})
}

func TestDestroy(t *testing.T) {
	f := newFake()
	h := newHandler(f)
	id := uuid.New()
	f.add(id)
	wantCode(t, call(h, "DELETE", "/v1/machines/"+id.String(), ""), 204, "")
	wantCode(t, call(h, "DELETE", "/v1/machines/"+id.String(), ""), 204, "") // nothing left: still 204
	if len(f.destroyed) != 2 || f.destroyed[0] != id {
		t.Fatalf("destroyed = %v", f.destroyed)
	}
	if f.left < 49*time.Second || f.left > 50*time.Second {
		t.Fatalf("destroy deadline = %s", f.left)
	}
	f.err = errDocker
	wantCode(t, call(h, "DELETE", "/v1/machines/"+id.String(), ""), 502, "backend_error")
	f.err = context.DeadlineExceeded
	wantCode(t, call(h, "DELETE", "/v1/machines/"+id.String(), ""), 504, "timeout")
}

func TestSessions(t *testing.T) {
	f := newFake()
	tr := activity.New(func() time.Time { return time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC) })
	h := New(Config{Name: "container", Backend: f, Scope: "dojo-it", Log: quiet, Activity: tr})
	rec := call(h, "GET", "/v1/sessions", "")
	wantCode(t, rec, 200, "")
	if strings.TrimSpace(rec.Body.String()) != `{"machines":[]}` {
		t.Fatalf("empty body = %s", rec.Body.String())
	}
	a, b, gone := uuid.New(), uuid.New(), uuid.New()
	f.add(a)
	f.addKind(b, backend.KindExam) // an exam machine's activity is reported like a lab's (3.12)
	tr.Open(a.String())
	tr.Open(a.String())
	tr.Open(gone.String()) // machine no longer in the backend
	tr.Open(b.String())
	rec = call(h, "GET", "/v1/sessions", "")
	wantCode(t, rec, 200, "")
	var got struct {
		Machines []struct {
			ID             string `json:"id"`
			Sessions       int    `json:"sessions"`
			FirstSessionAt string `json:"first_session_at"`
			LastActivityAt string `json:"last_activity_at"`
		} `json:"machines"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Machines) != 2 {
		t.Fatalf("machines = %+v", got.Machines)
	}
	for _, m := range got.Machines {
		if m.ID == gone.String() || m.FirstSessionAt != "2026-12-03T10:00:00Z" || m.LastActivityAt != "2026-12-03T10:00:00Z" || (m.ID == a.String()) != (m.Sessions == 2) {
			t.Fatalf("entry = %+v", m)
		}
	}
	f.err = errDocker
	wantCode(t, call(h, "GET", "/v1/sessions", ""), 502, "backend_error")
	wantCode(t, call(h, "POST", "/v1/sessions", ""), 405, "method_not_allowed")
}

func TestDestroyForgetsActivity(t *testing.T) {
	f := newFake()
	tr := activity.New(nil)
	h := New(Config{Name: "container", Backend: f, Scope: "dojo-it", Log: quiet, Activity: tr})
	id := uuid.New()
	f.add(id)
	tr.Open(id.String())
	f.err = errDocker
	wantCode(t, call(h, "DELETE", "/v1/machines/"+id.String(), ""), 502, "backend_error")
	if len(tr.Snapshot()) != 1 {
		t.Fatal("a failed destroy must keep the entry")
	}
	f.err = nil
	wantCode(t, call(h, "DELETE", "/v1/machines/"+id.String(), ""), 204, "")
	if len(tr.Snapshot()) != 0 {
		t.Fatal("destroy kept the entry")
	}
}

func TestDisconnectUnknownBadAndFailing(t *testing.T) {
	f := newFake()
	h := newHandler(f)
	id := uuid.New()
	wantCode(t, call(h, "POST", "/v1/machines/"+id.String()+"/disconnect", ""), 404, "not_found")
	wantCode(t, call(h, "POST", "/v1/machines/not-a-uuid/disconnect", ""), 400, "bad_request")
	wantCode(t, call(h, "GET", "/v1/machines/"+id.String()+"/disconnect", ""), 405, "method_not_allowed")
	f.add(id)
	wantCode(t, call(h, "POST", "/v1/machines/"+id.String()+"/disconnect", ""), 204, "")
	f.addKind(uuid.New(), backend.KindExam)
	f.err = errDocker
	wantCode(t, call(h, "POST", "/v1/machines/"+id.String()+"/disconnect", ""), 502, "backend_error")
}

func TestDisconnectTimesOutWhenASessionStaysOpen(t *testing.T) {
	f := newFake()
	tr := activity.New(nil)
	h := New(Config{Name: "container", Backend: f, Scope: "dojo-it", Log: quiet, Activity: tr, DisconnectWait: 50 * time.Millisecond})
	id := uuid.New()
	f.add(id)
	tr.Open(id.String()) // a session that never closes
	wantCode(t, call(h, "POST", "/v1/machines/"+id.String()+"/disconnect", ""), 504, "timeout")
}
