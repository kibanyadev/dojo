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

type fakeNotifs struct {
	state repo.Notifications
	err   error
	puts  [][]repo.PrefChange
	gets  int
}

func (f *fakeNotifs) GetNotifications(context.Context, pgtype.UUID) (repo.Notifications, error) {
	f.gets++
	return f.state, f.err
}

func (f *fakeNotifs) PutNotifications(_ context.Context, _ pgtype.UUID, in []repo.PrefChange) (repo.Notifications, error) {
	f.puts = append(f.puts, in)
	return f.state, f.err
}

func notifAuth(f *fakeNotifs) Auth {
	return Auth{Store: &fakeSessions{row: activeRow(time.Now(), false), cli: activeCLI(time.Now(), false)}, Notifications: &Notifications{Store: f}}
}

func bptr(b bool) *bool { return &b }

func TestNotificationsGet(t *testing.T) {
	f := &fakeNotifs{state: repo.Notifications{TimeZone: "Europe/Madrid", Prefs: []repo.PrefView{
		{Kind: "check", Push: bptr(true)}, {Kind: "weekly", Email: bptr(false)}}}}
	for _, bearer := range []bool{false, true} {
		rec := pushCall(t, notifAuth(f), NewRateLimits(1), http.MethodGet, notificationsPath, "", bearer)
		want := `{"time_zone":"Europe/Madrid","quiet_hours":{"from":"22:00","to":"08:00"},"prefs":[{"kind":"check","push":true,"email":null},{"kind":"weekly","push":null,"email":false}]}`
		if rec.Code != 200 || rec.Header().Get("Cache-Control") != "no-store" || strings.TrimSpace(rec.Body.String()) != want {
			t.Fatalf("bearer=%v: %d %q %q", bearer, rec.Code, rec.Header().Get("Cache-Control"), rec.Body)
		}
	}
}

func TestNotificationsPut(t *testing.T) {
	f := &fakeNotifs{state: repo.Notifications{TimeZone: "UTC", Prefs: []repo.PrefView{{Kind: "check", Push: bptr(false)}}}}
	body := `{"prefs":[{"kind":"story","push":false},{"kind":"role_passed","push":true,"email":false}]}`
	for _, bearer := range []bool{false, true} {
		f.puts = nil
		rec := pushCall(t, notifAuth(f), NewRateLimits(1), http.MethodPut, notificationsPath, body, bearer)
		if rec.Code != 200 || rec.Header().Get("Cache-Control") != "no-store" || !strings.Contains(rec.Body.String(), `"kind":"check","push":false`) {
			t.Fatalf("bearer=%v: %d %q", bearer, rec.Code, rec.Body)
		}
		if len(f.puts) != 1 || len(f.puts[0]) != 2 || f.puts[0][0].Kind != "story" || *f.puts[0][0].Push || f.puts[0][0].Email != nil ||
			f.puts[0][1].Kind != "role_passed" || !*f.puts[0][1].Push || *f.puts[0][1].Email {
			t.Fatalf("bearer=%v: stored %+v", bearer, f.puts)
		}
	}
}

func TestNotificationsPutRejects(t *testing.T) {
	seven := `{"prefs":[` + strings.Repeat(`{"kind":"check","push":true},`, 6) + `{"kind":"news","email":true}]}`
	for name, body := range map[string]string{
		"empty list":          `{"prefs":[]}`,
		"no prefs":            `{}`,
		"seven entries":       seven,
		"unknown kind":        `{"prefs":[{"kind":"streak","push":true}]}`,
		"push on weekly":      `{"prefs":[{"kind":"weekly","push":true}]}`,
		"push on news":        `{"prefs":[{"kind":"news","push":false}]}`,
		"email on check":      `{"prefs":[{"kind":"check","email":true}]}`,
		"email on story":      `{"prefs":[{"kind":"story","email":false}]}`,
		"email on exam":       `{"prefs":[{"kind":"exam","email":true}]}`,
		"duplicate kind":      `{"prefs":[{"kind":"check","push":true},{"kind":"check","push":false}]}`,
		"no channel":          `{"prefs":[{"kind":"check"}]}`,
		"null channel only":   `{"prefs":[{"kind":"check","push":null}]}`,
		"string boolean":      `{"prefs":[{"kind":"check","push":"yes"}]}`,
		"number boolean":      `{"prefs":[{"kind":"check","push":1}]}`,
		"unknown entry field": `{"prefs":[{"kind":"check","push":true,"sms":true}]}`,
		"unknown field":       `{"prefs":[{"kind":"check","push":true}],"time_zone":"UTC"}`,
		"missing kind":        `{"prefs":[{"push":true}]}`,
		"trailing body":       `{"prefs":[{"kind":"check","push":true}]} {}`,
		"not json":            `nope`,
	} {
		f := &fakeNotifs{}
		rec := pushCall(t, notifAuth(f), NewRateLimits(1), http.MethodPut, notificationsPath, body, false)
		if rec.Code != 400 || strings.TrimSpace(rec.Body.String()) != `{"error":"bad_request"}` || len(f.puts) != 0 {
			t.Errorf("%s: %d %q (stored %d)", name, rec.Code, rec.Body, len(f.puts))
		}
	}
}

func TestNotificationsPutAllSixKinds(t *testing.T) {
	f := &fakeNotifs{}
	body := `{"prefs":[{"kind":"check","push":true},{"kind":"story","push":true},{"kind":"role_passed","push":true,"email":true},{"kind":"exam","push":true},{"kind":"weekly","email":true},{"kind":"news","email":false}]}`
	if rec := pushCall(t, notifAuth(f), NewRateLimits(1), http.MethodPut, notificationsPath, body, false); rec.Code != 200 || len(f.puts) != 1 || len(f.puts[0]) != 6 {
		t.Fatalf("%d %q", rec.Code, rec.Body)
	}
}

func TestNotificationsPutNeedsCSRFAndJSON(t *testing.T) {
	f := &fakeNotifs{}
	req := httptest.NewRequest(http.MethodPut, notificationsPath, strings.NewReader(`{"prefs":[{"kind":"check","push":true}]}`))
	req.AddCookie(&http.Cookie{Name: SessionCookie, Value: goodToken})
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	New(fakeReady{}, notifAuth(f), NewRateLimits(1), nil, nil).ServeHTTP(rec, req)
	if rec.Code != 403 || len(f.puts) != 0 {
		t.Fatalf("no csrf: %d %q", rec.Code, rec.Body)
	}
	req = httptest.NewRequest(http.MethodPut, notificationsPath, strings.NewReader(`{"prefs":[{"kind":"check","push":true}]}`))
	req.Header.Set("Authorization", "Bearer "+goodCLIToken)
	req.Header.Set("Content-Type", "text/plain")
	rec = httptest.NewRecorder()
	New(fakeReady{}, notifAuth(f), NewRateLimits(1), nil, nil).ServeHTTP(rec, req)
	if rec.Code != 400 || len(f.puts) != 0 {
		t.Fatalf("text/plain: %d %q", rec.Code, rec.Body)
	}
}

func TestNotificationsNeedASession(t *testing.T) {
	for _, m := range []string{http.MethodGet, http.MethodPut} {
		req := httptest.NewRequest(m, notificationsPath, strings.NewReader(`{}`))
		rec := httptest.NewRecorder()
		New(fakeReady{}, notifAuth(&fakeNotifs{}), NewRateLimits(1), nil, nil).ServeHTTP(rec, req)
		if rec.Code != 401 {
			t.Errorf("%s: %d", m, rec.Code)
		}
	}
}

func TestNotificationsStoreFailureIsOpaque(t *testing.T) {
	f := &fakeNotifs{err: errors.New("secret detail ada@example.com")}
	for _, m := range []string{http.MethodGet, http.MethodPut} {
		rec := pushCall(t, notifAuth(f), NewRateLimits(1), m, notificationsPath, `{"prefs":[{"kind":"check","push":true}]}`, false)
		if rec.Code != 500 || strings.Contains(rec.Body.String(), "secret") || !strings.Contains(rec.Body.String(), "server_error") {
			t.Errorf("%s: %d %q", m, rec.Code, rec.Body)
		}
	}
	f = &fakeNotifs{err: repo.ErrLearnerGone}
	if rec := pushCall(t, notifAuth(f), NewRateLimits(1), http.MethodPut, notificationsPath, `{"prefs":[{"kind":"check","push":true}]}`, false); rec.Code != 401 {
		t.Errorf("gone: %d", rec.Code)
	}
}

func TestNotificationsPutSpendsTheWriteBudget(t *testing.T) {
	rl := NewRateLimits(1)
	f := &fakeNotifs{}
	a := notifAuth(f)
	body := `{"prefs":[{"kind":"check","push":true}]}`
	for i := range writeBurst {
		if rec := pushCall(t, a, rl, http.MethodPut, notificationsPath, body, false); rec.Code != 200 {
			t.Fatalf("put %d: %d", i, rec.Code)
		}
	}
	if rec := pushCall(t, a, rl, http.MethodPut, notificationsPath, body, false); rec.Code != 429 {
		t.Fatalf("over budget: %d", rec.Code)
	}
	if rec := pushCall(t, a, rl, http.MethodGet, notificationsPath, "", false); rec.Code != 200 {
		t.Fatalf("a read after writes: %d", rec.Code)
	}
}

func TestPrefKindsMatchTheSpec(t *testing.T) {
	want := map[string][4]bool{ // push channel, email channel, push default, email default
		"check": {true, false, true, false}, "story": {true, false, true, false}, "role_passed": {true, true, true, true},
		"exam": {true, false, true, false}, "weekly": {false, true, false, true}, "news": {false, true, false, false},
	}
	if len(repo.PrefKinds) != len(want) {
		t.Fatalf("%d kinds", len(repo.PrefKinds))
	}
	for _, k := range repo.PrefKinds {
		w := want[k.Kind]
		if got := [4]bool{k.HasPush, k.HasEmail, k.DefaultPush, k.DefaultEmail}; got != w {
			t.Errorf("%s: %v want %v", k.Kind, got, w)
		}
	}
}
