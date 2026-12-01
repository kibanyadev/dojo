package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kibanyadev/dojo/internal/server/repo"
)

type fakeCanceler struct {
	res   repo.CancelLabResult
	err   error
	asked []pgtype.UUID
}

func (f *fakeCanceler) CancelLab(_ context.Context, learner pgtype.UUID) (repo.CancelLabResult, error) {
	f.asked = append(f.asked, learner)
	return f.res, f.err
}

func cancelHandler(c *fakeCanceler, rl *RateLimits) http.Handler {
	f := &fakeSessions{row: activeRow(time.Now(), false), learner: repo.Learner{Username: "ada"}}
	return New(fakeReady{}, Auth{Store: f, Labs: &Labs{Canceler: c}}, rl, nil, nil)
}

func deleteCurrent(h http.Handler, csrf bool) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodDelete, "/v1/labs/current", nil)
	if csrf {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(CSRFHeader, "1")
	}
	req.AddCookie(&http.Cookie{Name: SessionCookie, Value: goodToken})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestDeleteLabsCurrentAnswers(t *testing.T) {
	stopping := repo.GetLabViewRow{State: "stopping", ItemID: pgtype.Text{String: "a/b", Valid: true}}
	cases := []struct {
		name string
		c    *fakeCanceler
		code int
		want string
	}{
		{"canceled", &fakeCanceler{res: repo.CancelLabResult{Lab: stopping, Found: true}}, 202, `"state":"stopping"`},
		{"nothing active", &fakeCanceler{}, 204, ``},
		{"error", &fakeCanceler{err: context.DeadlineExceeded}, 500, `"server_error"`},
	}
	for _, c := range cases {
		rec := deleteCurrent(cancelHandler(c.c, NewRateLimits(1)), true)
		if rec.Code != c.code || !strings.Contains(rec.Body.String(), c.want) || rec.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s: %d %s %v", c.name, rec.Code, rec.Body, rec.Header())
		}
		if c.code == 204 && rec.Body.Len() != 0 {
			t.Errorf("%s: 204 has a body %q", c.name, rec.Body)
		}
	}
}

func TestDeleteLabsCurrentActsOnlyOnTheCallersLab(t *testing.T) {
	c := &fakeCanceler{}
	deleteCurrent(cancelHandler(c, NewRateLimits(1)), true)
	if len(c.asked) != 1 || c.asked[0] != activeRow(time.Now(), false).LearnerID {
		t.Fatalf("asked %v", c.asked)
	}
}

func TestDeleteLabsCurrentNeedsCSRFAndASession(t *testing.T) {
	c := &fakeCanceler{}
	h := cancelHandler(c, NewRateLimits(1))
	if rec := deleteCurrent(h, false); rec.Code != 403 || !strings.Contains(rec.Body.String(), "csrf_rejected") || len(c.asked) != 0 {
		t.Fatalf("no csrf: %d %s calls=%d", rec.Code, rec.Body, len(c.asked))
	}
	req := httptest.NewRequest(http.MethodDelete, "/v1/labs/current", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 401 || len(c.asked) != 0 {
		t.Fatalf("anonymous: %d calls=%d", rec.Code, len(c.asked))
	}
}

func TestDeleteLabsCurrentTakesTheWriteBudget(t *testing.T) {
	c := &fakeCanceler{}
	rl := NewRateLimits(1)
	rl.Write = newMemLimiter(2, time.Hour, 100, time.Now)
	h := cancelHandler(c, rl)
	deleteCurrent(h, true)
	deleteCurrent(h, true)
	if rec := deleteCurrent(h, true); rec.Code != 429 || rec.Header().Get("Retry-After") == "" || len(c.asked) != 2 {
		t.Fatalf("over budget: %d calls=%d", rec.Code, len(c.asked))
	}
}
