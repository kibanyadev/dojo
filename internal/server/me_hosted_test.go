package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kibanyadev/dojo/internal/server/repo"
)

func getMe(t *testing.T, a Auth) string {
	t.Helper()
	f := newPatchFake()
	f.row = activeRow(time.Now(), false)
	a.Store = f
	req := httptest.NewRequest(http.MethodGet, "/v1/me", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookie, Value: goodToken})
	rec := httptest.NewRecorder()
	New(fakeReady{}, a, NewRateLimits(1), nil, nil).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	return rec.Body.String()
}

func TestMeHostedOpen(t *testing.T) {
	if body := getMe(t, Auth{}); !strings.Contains(body, `"hosted_open":false`) {
		t.Fatalf("no runner: %s", body)
	}
	for open, want := range map[bool]string{true: `"hosted_open":true`, false: `"hosted_open":false`} {
		a := Auth{HostedOpen: func(context.Context) bool { return open }}
		if body := getMe(t, a); !strings.Contains(body, want) {
			t.Fatalf("flag %v: %s", open, body)
		}
	}
}

func TestPatchMeAnswerHasNoHostedOpen(t *testing.T) {
	rec := doPatch(t, newPatchFake(), patchCall{cookie: true, csrf: true, body: `{"language":"es"}`})
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "hosted_open") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

func TestMeQuota(t *testing.T) {
	q := repo.Quota{Plan: "free", Month: "2027-01", UsedS: 12000, Allowance: 36000, LeftS: 24000, State: "ok",
		ResetsAt: time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC)}
	a := Auth{Quota: func(context.Context, pgtype.UUID) (repo.Quota, error) { return q, nil }}
	want := `"quota":{"plan":"free","month":"2027-01","used_s":12000,"allowance_s":36000,"left_s":24000,` +
		`"pack_left_s":0,"soft_cap_s":null,"hard_cap_s":null,"state":"ok","resets_at":"2027-02-01T00:00:00Z"}`
	if body := getMe(t, a); !strings.Contains(body, want) {
		t.Fatalf("quota shape: %s", body)
	}
	if body := getMe(t, Auth{}); strings.Contains(body, "quota") {
		t.Fatalf("no quota reader: %s", body)
	}
	bad := Auth{Quota: func(context.Context, pgtype.UUID) (repo.Quota, error) { return repo.Quota{}, errors.New("db") }}
	f := newPatchFake()
	f.row = activeRow(time.Now(), false)
	bad.Store = f
	req := httptest.NewRequest(http.MethodGet, "/v1/me", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookie, Value: goodToken})
	rec := httptest.NewRecorder()
	New(fakeReady{}, bad, NewRateLimits(1), nil, nil).ServeHTTP(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("quota failure: %d %s", rec.Code, rec.Body)
	}
}

func TestMeExtraTimeAndExamOpen(t *testing.T) {
	body := getMe(t, Auth{})
	if !strings.Contains(body, `"extra_time":false`) || !strings.Contains(body, `"exam_open":false`) {
		t.Fatalf("defaults: %s", body)
	}
	f := newPatchFake()
	f.examOpen, f.learner.ExtraTime = true, true
	f.row = activeRow(time.Now(), false)
	req := httptest.NewRequest(http.MethodGet, "/v1/me", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookie, Value: goodToken})
	rec := httptest.NewRecorder()
	New(fakeReady{}, Auth{Store: f}, NewRateLimits(1), nil, nil).ServeHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), `"extra_time":true`) || !strings.Contains(rec.Body.String(), `"exam_open":true`) {
		t.Fatalf("set: %s", rec.Body)
	}
}

func TestPatchMeExtraTime(t *testing.T) {
	f := newPatchFake()
	rec := doPatch(t, f, patchCall{cookie: true, csrf: true, body: `{"extra_time":true}`})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"extra_time":true`) || strings.Contains(rec.Body.String(), "exam_open") || !f.learner.ExtraTime {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if rec := doPatch(t, f, patchCall{cookie: true, csrf: true, body: `{"extra_time":"yes"}`}); rec.Code != http.StatusBadRequest {
		t.Fatalf("string: %d", rec.Code)
	}
}
