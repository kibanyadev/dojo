//go:build integration

package server_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

const defaultPrefs = `[{"kind":"check","push":true,"email":null},{"kind":"story","push":true,"email":null},` +
	`{"kind":"role_passed","push":true,"email":true},{"kind":"exam","push":true,"email":null},` +
	`{"kind":"weekly","push":null,"email":true},{"kind":"news","push":null,"email":false}]`

func prefsOf(t *testing.T, body string) string {
	t.Helper()
	var r struct {
		TimeZone   string          `json:"time_zone"`
		QuietHours map[string]any  `json:"quiet_hours"`
		Prefs      json.RawMessage `json:"prefs"`
	}
	if err := json.Unmarshal([]byte(body), &r); err != nil || r.QuietHours["from"] != "22:00" || r.QuietHours["to"] != "08:00" {
		t.Fatalf("notifications body: %q", body)
	}
	return string(r.Prefs)
}

func getPrefs(t *testing.T, b *browser) string {
	t.Helper()
	code, out := b.getJSON("/v1/me/notifications")
	if code != http.StatusOK {
		t.Fatalf("get prefs: %d %s", code, out)
	}
	return prefsOf(t, out)
}

func TestNotificationsDefaultsPartialAndIsolationIntegration(t *testing.T) {
	ada, bob := pushFixture(t)
	resp, err := ada.c.Get(apiURL(t) + "/v1/me/notifications")
	if err != nil {
		t.Fatal(err)
	}
	if resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("cache-control: %q", resp.Header.Get("Cache-Control"))
	}
	resp.Body.Close()
	code, out := ada.getJSON("/v1/me/notifications")
	var z struct {
		TimeZone string `json:"time_zone"`
	}
	_ = json.Unmarshal([]byte(out), &z)
	if code != 200 || z.TimeZone != "UTC" || prefsOf(t, out) != defaultPrefs {
		t.Fatalf("defaults: %d %s", code, out)
	}
	if n := asOwner(t, "SELECT count(*) FROM notification_prefs"); n != "0" {
		t.Fatalf("a read stored rows: %s", n)
	}

	code, out = ada.send(http.MethodPut, "/v1/me/notifications", `{"prefs":[{"kind":"story","push":false}]}`, true)
	want := strings.Replace(defaultPrefs, `{"kind":"story","push":true`, `{"kind":"story","push":false`, 1)
	if code != 200 || prefsOf(t, out) != want || getPrefs(t, ada) != want {
		t.Fatalf("one kind: %d %s", code, out)
	}
	// A partial update of one channel keeps the other, and nothing else changes.
	if code, out = ada.send(http.MethodPut, "/v1/me/notifications", `{"prefs":[{"kind":"role_passed","email":false}]}`, true); code != 200 {
		t.Fatalf("email only: %d %s", code, out)
	}
	if code, out = ada.send(http.MethodPut, "/v1/me/notifications", `{"prefs":[{"kind":"role_passed","push":false},{"kind":"news","email":true}]}`, true); code != 200 {
		t.Fatalf("push only: %d %s", code, out)
	}
	want = strings.Replace(want, `{"kind":"role_passed","push":true,"email":true}`, `{"kind":"role_passed","push":false,"email":false}`, 1)
	want = strings.Replace(want, `{"kind":"news","push":null,"email":false}`, `{"kind":"news","push":null,"email":true}`, 1)
	if got := prefsOf(t, out); got != want || getPrefs(t, ada) != want {
		t.Fatalf("merged: %s\nwant %s", got, want)
	}
	if n := asOwner(t, "SELECT count(*) FROM notification_prefs"); n != "3" {
		t.Fatalf("rows: %s, want only the kinds sent (story, role_passed, news)", n)
	}
	// Setting the same value twice is a 200 and one row.
	if code, _ = ada.send(http.MethodPut, "/v1/me/notifications", `{"prefs":[{"kind":"story","push":false}]}`, true); code != 200 {
		t.Fatalf("repeat: %d", code)
	}
	if n := asOwner(t, "SELECT count(*) FROM notification_prefs"); n != "3" {
		t.Fatalf("rows after a repeat: %s", n)
	}
	if got := getPrefs(t, bob); got != defaultPrefs {
		t.Fatalf("bob changed: %s", got)
	}
	// All six in one request.
	all := `{"prefs":[{"kind":"check","push":false},{"kind":"story","push":true},{"kind":"role_passed","push":true,"email":true},` +
		`{"kind":"exam","push":false},{"kind":"weekly","email":false},{"kind":"news","email":false}]}`
	if code, out = ada.send(http.MethodPut, "/v1/me/notifications", all, true); code != 200 || !strings.Contains(prefsOf(t, out), `{"kind":"weekly","push":null,"email":false}`) {
		t.Fatalf("six kinds: %d %s", code, out)
	}
}

func TestNotificationsRefusalsIntegration(t *testing.T) {
	ada, _ := pushFixture(t)
	seven := `{"prefs":[` + strings.Repeat(`{"kind":"check","push":true},`, 6) + `{"kind":"news","email":true}]}`
	for name, body := range map[string]string{
		"empty list":     `{"prefs":[]}`,
		"seven entries":  seven,
		"push on weekly": `{"prefs":[{"kind":"story","push":false},{"kind":"weekly","push":true}]}`,
		"push on news":   `{"prefs":[{"kind":"news","push":true}]}`,
		"email on check": `{"prefs":[{"kind":"check","email":true}]}`,
		"email on exam":  `{"prefs":[{"kind":"exam","email":false}]}`,
		"unknown kind":   `{"prefs":[{"kind":"streak","push":true}]}`,
		"duplicate kind": `{"prefs":[{"kind":"check","push":true},{"kind":"check","push":false}]}`,
		"unknown field":  `{"prefs":[{"kind":"check","push":true}],"extra":1}`,
	} {
		if code, out := ada.send(http.MethodPut, "/v1/me/notifications", body, true); code != http.StatusBadRequest || out != "{\"error\":\"bad_request\"}\n" {
			t.Errorf("%s: %d %q", name, code, out)
		}
	}
	if n := asOwner(t, "SELECT count(*) FROM notification_prefs"); n != "0" {
		t.Fatalf("a refused request wrote %s rows", n)
	}
	if got := getPrefs(t, ada); got != defaultPrefs {
		t.Fatalf("prefs after refusals: %s", got)
	}
}

func TestNotificationsBearerAndCSRFIntegration(t *testing.T) {
	resetLearners(t, "1001", "1002")
	signUp(t, "ada")
	signUp(t, "bob")
	c := newCLIClient(t)
	tok := cliToken(t, c, "ada")
	code, out := c.call(http.MethodPut, "/v1/me/notifications", tok, map[string]any{"prefs": []map[string]any{{"kind": "check", "push": false}}})
	if code != 200 || !strings.Contains(prefsOf(t, out), `{"kind":"check","push":false,"email":null}`) {
		t.Fatalf("bearer put: %d %s", code, out)
	}
	code, out = c.call(http.MethodGet, "/v1/me/notifications", tok, nil)
	if code != 200 || !strings.Contains(prefsOf(t, out), `{"kind":"check","push":false,"email":null}`) {
		t.Fatalf("bearer get: %d %s", code, out)
	}
	if code, _ = c.call(http.MethodGet, "/v1/me/notifications", "", nil); code != http.StatusUnauthorized {
		t.Fatalf("anonymous get: %d", code)
	}
	if code, _ = c.call(http.MethodPut, "/v1/me/notifications", "", map[string]any{"prefs": []map[string]any{{"kind": "check", "push": true}}}); code != http.StatusUnauthorized {
		t.Fatalf("anonymous put: %d", code)
	}

	bob := newBrowser(t)
	if resp := bob.signIn("bob", "", "age=on&terms=on", false); resp.Header.Get("Location") != "/app" {
		t.Fatalf("bob sign-in: %q", resp.Header.Get("Location"))
	}
	if code, out = bob.send(http.MethodPut, "/v1/me/notifications", `{"prefs":[{"kind":"check","push":false}]}`, false); code != http.StatusForbidden || !strings.Contains(out, "csrf_rejected") {
		t.Fatalf("cookie without csrf: %d %s", code, out)
	}
	if got := getPrefs(t, bob); got != defaultPrefs {
		t.Fatalf("bob changed without csrf: %s", got)
	}
	// ada's bearer change is not bob's.
	if n := asOwner(t, "SELECT count(*) FROM notification_prefs"); n != "1" {
		t.Fatalf("rows: %s", n)
	}
}

func TestPatchMeTimeZoneIntegration(t *testing.T) {
	ada, bob := pushFixture(t)
	code, out := ada.patch(`{"time_zone":"Asia/Tokyo"}`, true)
	var me map[string]any
	if code != 200 || json.Unmarshal([]byte(out), &me) != nil || me["username"] != "ada" {
		t.Fatalf("patch: %d %s", code, out)
	}
	if got := asOwner(t, "SELECT time_zone FROM learners WHERE github_id = 1001"); got != "Asia/Tokyo" {
		t.Fatalf("stored: %q", got)
	}
	_, nOut := ada.getJSON("/v1/me/notifications")
	var n struct {
		TimeZone string `json:"time_zone"`
	}
	if json.Unmarshal([]byte(nOut), &n) != nil || n.TimeZone != "Asia/Tokyo" {
		t.Fatalf("notifications zone: %s", nOut)
	}
	if got := asOwner(t, "SELECT coalesce(time_zone, 'null') FROM learners WHERE github_id = 1002"); got != "null" {
		t.Fatalf("bob's zone: %q", got)
	}
	// With another field, in one request.
	if code, out = ada.patch(`{"language":"es","time_zone":"Europe/Madrid"}`, true); code != 200 || !strings.Contains(out, `"language":"es"`) {
		t.Fatalf("with language: %d %s", code, out)
	}
	for name, body := range map[string]string{
		"unknown zone": `{"time_zone":"Mars/Olympus"}`, "Local": `{"time_zone":"Local"}`, "empty": `{"time_zone":""}`,
		"long": `{"time_zone":"` + strings.Repeat("a", 65) + `"}`, "null alone": `{"time_zone":null}`, "number": `{"time_zone":3}`,
		"bad beside a valid field": `{"language":"en","time_zone":"Mars/Olympus"}`,
	} {
		if code, out := ada.patch(body, true); code != http.StatusBadRequest || out != "{\"error\":\"bad_request\"}\n" {
			t.Errorf("%s: %d %q", name, code, out)
		}
	}
	if got := asOwner(t, "SELECT time_zone || ' ' || language FROM learners WHERE github_id = 1001"); got != "Europe/Madrid es" {
		t.Fatalf("a refused patch changed the learner: %q", got)
	}
	if code, _ = bob.patch(`{"time_zone":"Europe/Madrid"}`, false); code != http.StatusForbidden {
		t.Fatalf("no csrf: %d", code)
	}
}
