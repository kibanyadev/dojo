package routes

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kibanyadev/dojo/internal/runner/activity"
	"github.com/kibanyadev/dojo/internal/runner/backend"
)

const validCheck = `{"version":1,"checks":[{"id":"motd","item":"fixes","path":"/etc/motd","text":{"has_line":"hi"}}],"watch":[],"baseline":{}}`

func TestDetach(t *testing.T) {
	f := newFake()
	tr := activity.New(nil)
	h := New(Config{Name: "container", Backend: f, Scope: "dojo-it", Log: quiet, Activity: tr})
	id := uuid.New()
	f.addKind(id, backend.KindExam)
	tr.Open(id.String())
	rec := call(h, "POST", "/v1/machines/"+id.String()+"/detach", "")
	wantCode(t, rec, 200, "")
	if got, want := strings.TrimSpace(rec.Body.String()), `{"disk":{"id":"`+id.String()+`","detached_at":"2026-12-02T03:04:05Z"}}`; got != want {
		t.Fatalf("body = %s, want %s", got, want)
	}
	if strings.Join(f.calls, ",") != "stop,detach" {
		t.Fatalf("calls = %v, want stop then detach", f.calls)
	}
	if f.left2 <= 0 || f.left2 > DetachTimeout {
		t.Fatalf("deadline left = %v", f.left2)
	}
	if len(tr.Snapshot()) != 0 {
		t.Fatal("detach kept the activity entry")
	}
	wantCode(t, call(h, "POST", "/v1/machines/"+id.String()+"/detach", ""), 200, "") // idempotent
}

func TestDetachErrors(t *testing.T) {
	id := uuid.New()
	for _, tc := range []struct {
		name  string
		setup func(*fakeBackend)
		code  int
		body  string
		calls string
	}{
		{"unknown machine", func(*fakeBackend) {}, 404, "not_found", ""},
		{"a lab is never stopped", func(f *fakeBackend) { f.addKind(id, backend.KindLab) }, 409, "kind_mismatch", ""},
		{"stop finds nothing", func(f *fakeBackend) { f.addKind(id, backend.KindExam); f.errs["stop"] = backend.ErrNotFound }, 404, "not_found", "stop"},
		{"detach says lab", func(f *fakeBackend) { f.addKind(id, backend.KindExam); f.errs["detach"] = backend.ErrKindMismatch }, 409, "kind_mismatch", "stop,detach"},
		{"stop fails", func(f *fakeBackend) { f.addKind(id, backend.KindExam); f.errs["stop"] = errDocker }, 502, "backend_error", "stop"},
		{"detach fails", func(f *fakeBackend) { f.addKind(id, backend.KindExam); f.errs["detach"] = errDocker }, 502, "backend_error", "stop,detach"},
		{"deadline", func(f *fakeBackend) { f.addKind(id, backend.KindExam); f.errs["stop"] = context.DeadlineExceeded }, 504, "timeout", "stop"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake()
			f.errs = map[string]error{}
			tc.setup(f)
			rec := call(newHandler(f), "POST", "/v1/machines/"+id.String()+"/detach", "")
			wantCode(t, rec, tc.code, tc.body)
			if strings.Contains(rec.Body.String(), "secret") || strings.Join(f.calls, ",") != tc.calls {
				t.Fatalf("body %s, calls %v, want %q", rec.Body.String(), f.calls, tc.calls)
			}
		})
	}
	t.Run("list fails", func(t *testing.T) {
		f := newFake()
		f.err = errDocker
		wantCode(t, call(newHandler(f), "POST", "/v1/machines/"+id.String()+"/detach", ""), 502, "backend_error")
	})
}

func TestCheck(t *testing.T) {
	f := newFake()
	f.checkRes = backend.CheckResult{Output: []byte(`{"version":1,"results":[]}`), Duration: time.Second}
	id := uuid.NewString()
	rec := call(newHandler(f), "POST", "/v1/disks/"+id+"/check", validCheck)
	wantCode(t, rec, 200, "")
	if rec.Body.String() != `{"version":1,"results":[]}` {
		t.Fatalf("body = %q, want dojo-check's bytes as printed", rec.Body.String())
	}
	if f.checkDsk.ID != id || string(f.checkReq.Spec) != validCheck || f.checkReq.Timeout != backend.CheckTimeout {
		t.Fatalf("disk %+v request %q timeout %v", f.checkDsk, f.checkReq.Spec, f.checkReq.Timeout)
	}
	if f.left2 <= 0 || f.left2 > CheckRouteTimeout {
		t.Fatalf("deadline left = %v", f.left2)
	}
}

func TestCheckRefusesBadInputBeforeTheBackend(t *testing.T) {
	id := uuid.NewString()
	over := validCheck[:len(validCheck)-1] + `,"pad":"` + strings.Repeat("a", backend.MaxCheckSpec) + `"}`
	for name, body := range map[string]string{
		"empty": "", "not json": "x", "no checks and no watch": `{"version":1,"checks":[],"watch":[],"baseline":{}}`,
		"unknown key": validCheck[:len(validCheck)-1] + `,"extra":1}`, "over 256 KiB": over,
	} {
		t.Run(name, func(t *testing.T) {
			f := newFake()
			wantCode(t, call(newHandler(f), "POST", "/v1/disks/"+id+"/check", body), 400, "bad_request")
			if len(f.calls) != 0 {
				t.Fatalf("the backend was called: %v", f.calls)
			}
		})
	}
	t.Run("wrong content type", func(t *testing.T) {
		req := httptest.NewRequest("POST", "/v1/disks/"+id+"/check", strings.NewReader(validCheck))
		req.Header.Set("Content-Type", "text/plain")
		rec := httptest.NewRecorder()
		newHandler(newFake()).ServeHTTP(rec, req)
		wantCode(t, rec, 400, "bad_request")
	})
	t.Run("bad id", func(t *testing.T) {
		wantCode(t, call(newHandler(newFake()), "POST", "/v1/disks/"+strings.ToUpper(id)+"/check", validCheck), 400, "bad_request")
	})
}

func TestCheckErrors(t *testing.T) {
	id := uuid.NewString()
	big := strings.Repeat("a", 16<<10+1)
	for _, tc := range []struct {
		name string
		err  error
		out  string
		code int
		body string
	}{
		{"no such disk", backend.ErrNotFound, "", 404, "not_found"},
		{"disk in use", backend.ErrInUse, "", 409, "in_use"},
		{"checker failed", errDocker, "", 502, "checker_failed"},
		{"deadline", context.DeadlineExceeded, "", 504, "timeout"},
		{"answer over 16 KiB", nil, `"` + big + `"`, 502, "checker_failed"},
		{"empty answer", nil, "", 502, "checker_failed"},
		{"answer is not json", nil, "oops", 502, "checker_failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake()
			f.errs = map[string]error{"check": tc.err}
			f.checkRes = backend.CheckResult{Output: []byte(tc.out)}
			rec := call(newHandler(f), "POST", "/v1/disks/"+id+"/check", validCheck)
			wantCode(t, rec, tc.code, tc.body)
			if strings.Contains(rec.Body.String(), "secret") {
				t.Fatal("detail leaked")
			}
		})
	}
	t.Run("answer of exactly 16 KiB", func(t *testing.T) {
		f := newFake()
		out := `"` + strings.Repeat("a", 16<<10-2) + `"`
		f.checkRes = backend.CheckResult{Output: []byte(out)}
		wantCode(t, call(newHandler(f), "POST", "/v1/disks/"+id+"/check", validCheck), 200, "")
	})
}

func TestDeleteDisk(t *testing.T) {
	id := uuid.NewString()
	f := newFake()
	wantCode(t, call(newHandler(f), "DELETE", "/v1/disks/"+id, ""), 204, "")
	if len(f.deleted) != 1 || f.deleted[0] != id {
		t.Fatalf("deleted %v", f.deleted)
	}
	for _, tc := range []struct {
		err  error
		code int
		body string
	}{{backend.ErrInUse, 409, "in_use"}, {backend.ErrNotFound, 404, "not_found"}, {errDocker, 502, "backend_error"}, {context.DeadlineExceeded, 504, "timeout"}} {
		f := newFake()
		f.errs = map[string]error{"deletedisk": tc.err}
		rec := call(newHandler(f), "DELETE", "/v1/disks/"+id, "")
		wantCode(t, rec, tc.code, tc.body)
		if strings.Contains(rec.Body.String(), "secret") {
			t.Fatal("detail leaked")
		}
	}
	wantCode(t, call(newHandler(newFake()), "DELETE", "/v1/disks/not-a-uuid", ""), 400, "bad_request")
}

func TestListDisks(t *testing.T) {
	f := newFake()
	wantCode(t, call(newHandler(f), "GET", "/v1/disks", ""), 200, "")
	if body := strings.TrimSpace(call(newHandler(f), "GET", "/v1/disks", "").Body.String()); body != `{"disks":[]}` {
		t.Fatalf("empty list = %s", body)
	}
	a, b := uuid.NewString(), uuid.NewString()
	f.disks = []backend.Disk{{ID: a, DetachedAt: time.Date(2026, 12, 2, 3, 4, 5, 0, time.UTC)}, {ID: b, DetachedAt: time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)}}
	got := strings.TrimSpace(call(newHandler(f), "GET", "/v1/disks", "").Body.String())
	want := `{"disks":[{"id":"` + a + `","detached_at":"2026-12-02T03:04:05Z"},{"id":"` + b + `","detached_at":"2026-12-03T00:00:00Z"}]}`
	if got != want {
		t.Fatalf("list = %s, want %s", got, want)
	}
	f.errs = map[string]error{"listdisks": errDocker}
	wantCode(t, call(newHandler(f), "GET", "/v1/disks", ""), 502, "backend_error")
}

func TestDiskRoutesAreNotOnTheLoopbackListener(t *testing.T) {
	h := HealthOnly(Config{Name: "container", Backend: newFake(), Scope: "s", Log: quiet})
	wantCode(t, call(h, "GET", "/v1/disks", ""), 404, "not_found")
	wantCode(t, call(h, "DELETE", "/v1/disks/"+uuid.NewString(), ""), 404, "not_found")
}

type endless struct{ n int }

func (e *endless) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'a'
	}
	e.n += len(p)
	return len(p), nil
}

func TestCheckReadsNoMoreThanTheLimit(t *testing.T) {
	body := &endless{}
	req := httptest.NewRequest("POST", "/v1/disks/"+uuid.NewString()+"/check", body)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	newHandler(newFake()).ServeHTTP(rec, req)
	wantCode(t, rec, 400, "bad_request")
	if body.n > backend.MaxCheckSpec+64<<10 {
		t.Fatalf("read %d bytes, the limit is %d", body.n, backend.MaxCheckSpec)
	}
}
