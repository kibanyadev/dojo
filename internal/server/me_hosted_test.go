package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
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
