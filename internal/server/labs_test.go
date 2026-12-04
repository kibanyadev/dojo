package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kibanyadev/dojo/internal/server/repo"
)

type fakeStarter struct {
	got   []repo.StartLabParams
	res   repo.StartLabResult
	err   error
	calls int
}

func (f *fakeStarter) StartLab(_ context.Context, p repo.StartLabParams) (repo.StartLabResult, error) {
	f.calls++
	f.got = append(f.got, p)
	return f.res, f.err
}

func labsHandler(st *fakeStarter, open bool, rl *RateLimits) http.Handler {
	f := &fakeSessions{row: activeRow(time.Now(), false), learner: repo.Learner{Username: "ada"}}
	a := Auth{Store: f, Labs: &Labs{Starter: st, Open: func(context.Context) bool { return open }}}
	return New(fakeReady{}, a, rl, nil, nil)
}

func postLab(h http.Handler, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/v1/labs", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(CSRFHeader, "1")
	req.AddCookie(&http.Cookie{Name: SessionCookie, Value: goodToken})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestPostLabsAnswers(t *testing.T) {
	queued := repo.GetLabViewRow{State: "queued", QueuePosition: 3, ItemID: pgtype.Text{String: "a/b", Valid: true}}
	cases := []struct {
		name  string
		open  bool
		body  string
		res   repo.StartLabResult
		err   error
		code  int
		want  string
		calls int
	}{
		{"closed", false, `{"item_id":"a/b"}`, repo.StartLabResult{}, nil, 403, `"hosted_closed"`, 0},
		{"no item", true, `{}`, repo.StartLabResult{}, nil, 400, `"bad_request"`, 0},
		{"unknown field", true, `{"item_id":"a/b","x":1}`, repo.StartLabResult{}, nil, 400, `"bad_request"`, 0},
		{"cookie sends a key", true, `{"item_id":"a/b","ssh_public_key":"x"}`, repo.StartLabResult{}, nil, 400, `"bad_request"`, 0},
		{"unknown item", true, `{"item_id":"a/b"}`, repo.StartLabResult{}, repo.ErrUnknownItem, 404, `"not_found"`, 1},
		{"lab open", true, `{"item_id":"a/b"}`, repo.StartLabResult{}, &repo.LabOpenError{ItemID: "c/d"}, 409, `{"error":"lab_open","item_id":"c/d"}`, 1},
		{"hours used", true, `{"item_id":"a/b"}`, repo.StartLabResult{}, &repo.HoursUsedError{ResetsAt: time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC)}, 403, `{"error":"hours_used","resets_at":"2027-02-01T00:00:00Z"}`, 1},
		{"exam open", true, `{"item_id":"a/b"}`, repo.StartLabResult{}, repo.ErrExamOpen, 409, `{"error":"exam_open"}`, 1},
		{"fair use", true, `{"item_id":"a/b"}`, repo.StartLabResult{}, repo.ErrFairUse, 403, `{"error":"fair_use_reached"}`, 1},
		{"new start", true, `{"item_id":"a/b"}`, repo.StartLabResult{Lab: queued, Created: true}, nil, 202, `"queue_position":3`, 1},
		{"repeat", true, `{"item_id":"a/b"}`, repo.StartLabResult{Lab: queued}, nil, 200, `"state":"queued"`, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			st := &fakeStarter{res: c.res, err: c.err}
			rec := postLab(labsHandler(st, c.open, NewRateLimits(1)), c.body)
			if rec.Code != c.code || !strings.Contains(rec.Body.String(), c.want) || st.calls != c.calls {
				t.Fatalf("%d %s calls=%d, want %d %s calls=%d", rec.Code, rec.Body, st.calls, c.code, c.want, c.calls)
			}
		})
	}
}

func TestPostLabsBudget(t *testing.T) {
	st := &fakeStarter{res: repo.StartLabResult{Created: true}}
	rl := NewRateLimits(1)
	h := labsHandler(st, true, rl)
	for i := 0; i < labsBurst; i++ {
		if rec := postLab(h, `{"item_id":"a/b"}`); rec.Code != 202 {
			t.Fatalf("start %d: %d", i, rec.Code)
		}
	}
	rec := postLab(h, `{"item_id":"a/b"}`)
	if rec.Code != 429 || rec.Header().Get("Retry-After") == "" || st.calls != labsBurst {
		t.Fatalf("over budget: %d %q calls=%d", rec.Code, rec.Header().Get("Retry-After"), st.calls)
	}
}

func TestPostLabsIPBudget(t *testing.T) {
	st := &fakeStarter{res: repo.StartLabResult{Created: true}}
	rl := NewRateLimits(1)
	rl.Labs = newMemLimiter(100, time.Minute, 100, time.Now)
	rl.LabsIP = newMemLimiter(2, time.Hour, 100, time.Now)
	h := labsHandler(st, true, rl)
	for i := 0; i < 2; i++ {
		postLab(h, `{"item_id":"a/b"}`)
	}
	if rec := postLab(h, `{"item_id":"a/b"}`); rec.Code != 429 || st.calls != 2 {
		t.Fatalf("%d calls=%d", rec.Code, st.calls)
	}
}

func TestLabSteps(t *testing.T) {
	cases := []struct {
		state, step string
		keyed       bool
		want        string
	}{
		{"queued", "", false, "waiting waiting waiting waiting"},
		{"preparing", "", false, "active waiting waiting waiting"},
		{"preparing", "boot", false, "done done active waiting"},
		{"failed", "boot", false, "done done failed waiting"},
		{"ready", "key", true, "done done done done"},
		{"ready", "key", false, "done done done skipped"},
	}
	for _, c := range cases {
		var got []string
		for _, s := range labSteps(c.state, c.step, c.keyed) {
			got = append(got, s.State)
		}
		if strings.Join(got, " ") != c.want {
			t.Errorf("%s/%s: %v, want %s", c.state, c.step, got, c.want)
		}
	}
}

func bearerLab(st *fakeStarter, open bool, body string) *httptest.ResponseRecorder {
	f := &fakeSessions{cli: activeCLI(time.Now(), false), learner: repo.Learner{Username: "ada"}}
	a := Auth{Store: f, Labs: &Labs{Starter: st, Open: func(context.Context) bool { return open }}}
	req := httptest.NewRequest(http.MethodPost, "/v1/labs", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+goodCLIToken)
	rec := httptest.NewRecorder()
	New(fakeReady{}, a, NewRateLimits(1), nil, nil).ServeHTTP(rec, req)
	return rec
}

const testKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl ada@laptop"

func TestPostLabsBearerForwardsTheKeyAndToken(t *testing.T) {
	st := &fakeStarter{res: repo.StartLabResult{Created: true}}
	if rec := bearerLab(st, true, `{"item_id":"a/b","ssh_public_key":"`+testKey+`"}`); rec.Code != 202 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	g := st.got[0]
	wantTok := activeCLI(time.Now(), false).ID
	if g.Key != strings.TrimSuffix(testKey, " ada@laptop") || g.CLIToken != wantTok || g.ItemID != "a/b" {
		t.Fatalf("forwarded %+v", g)
	}
	// No key sent: nothing to store.
	st2 := &fakeStarter{res: repo.StartLabResult{Created: true}}
	bearerLab(st2, true, `{"item_id":"a/b"}`)
	if st2.got[0].Key != "" || st2.got[0].CLIToken.Valid {
		t.Fatalf("no key: %+v", st2.got[0])
	}
}

func TestPostLabsKeyChecks(t *testing.T) {
	st := &fakeStarter{}
	if rec := bearerLab(st, true, `{"item_id":"a/b","ssh_public_key":"ssh-rsa AAAA nope"}`); rec.Code != 400 || !strings.Contains(rec.Body.String(), `"invalid_key"`) || st.calls != 0 {
		t.Fatalf("bad key: %d %s", rec.Code, rec.Body)
	}
	// The flag comes first: closed beats a bad key (design 3.11 order of checks).
	if rec := bearerLab(st, false, `{"item_id":"a/b","ssh_public_key":"ssh-rsa AAAA nope"}`); rec.Code != 403 || !strings.Contains(rec.Body.String(), `"hosted_closed"`) {
		t.Fatalf("closed: %d %s", rec.Code, rec.Body)
	}
}

func TestPostLabsNoRowsIsAServerError(t *testing.T) {
	st := &fakeStarter{err: pgx.ErrNoRows}
	if rec := postLab(labsHandler(st, true, NewRateLimits(1)), `{"item_id":"a/b"}`); rec.Code != 500 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	st = &fakeStarter{err: repo.ErrLearnerGone}
	if rec := postLab(labsHandler(st, true, NewRateLimits(1)), `{"item_id":"a/b"}`); rec.Code != 401 {
		t.Fatalf("gone: %d", rec.Code)
	}
}
