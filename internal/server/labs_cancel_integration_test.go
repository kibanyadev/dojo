//go:build integration

package server_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

// cancel sends DELETE /v1/labs/current with the bearer.
func (u labUser) cancel() (int, map[string]any) {
	code, out := u.c.call(http.MethodDelete, "/v1/labs/current", u.tok, nil)
	return code, decodeLab(out)
}

func decodeLab(out string) map[string]any {
	var m map[string]any
	_ = json.Unmarshal([]byte(out), &m)
	return m
}

func stoppedEvents(t *testing.T, github string) string {
	t.Helper()
	return strings.TrimSpace(asOwner(t, "SELECT count(*) FROM events e JOIN learners l ON l.id = e.learner_id WHERE l.github_id = "+github+" AND e.type = 'lab.stopped'"))
}

func machineRow(t *testing.T, id string) string {
	t.Helper()
	return strings.TrimSpace(asOwner(t, "SELECT state || '/' || coalesce(end_reason, '') || '/' || (ended_at IS NOT NULL) FROM machines WHERE id = '"+id+"'"))
}

func openMachineStream(t *testing.T, login string) *sseStream {
	t.Helper()
	b := newBrowser(t)
	if resp := b.signIn(login, "", "age=on&terms=on", false); resp.Header.Get("Location") != "/app" {
		t.Fatalf("%s sign-in", login)
	}
	s := openStream(t, apiURL(t), cookieOf(t, b))
	s.next("ready", 5*time.Second)
	return s
}

func TestLabsCancelQueuedEndsAtOnce(t *testing.T) {
	hostedLabs(t, 10, 1)
	u := labFixture(t, "ada", "bob", "cy")
	u["ada"].start("foundations/a", "")
	_, m := u["bob"].start("foundations/a", "")
	bobLab := labOf(t, m)["id"].(string)
	u["cy"].start("foundations/a", "")
	bobS, cyS := openMachineStream(t, "bob"), openMachineStream(t, "cy")

	code, out := u["bob"].cancel()
	lab := labOf(t, out)
	if code != 202 || lab["id"] != bobLab || lab["state"] != "ended" || lab["end_reason"] != "canceled" || lab["ended_at"] == nil {
		t.Fatalf("cancel queued: %d %v", code, out)
	}
	if got := machineRow(t, bobLab); got != "destroyed/canceled/true" {
		t.Fatalf("row: %s", got)
	}
	if n := stoppedEvents(t, "1002"); n != "1" {
		t.Fatalf("lab.stopped rows: %s", n)
	}
	got := machineEvents(bobS, 1500*time.Millisecond)
	if len(got) != 1 || got[0] != `{"id":"`+bobLab+`","state":"ended"}` {
		t.Fatalf("bob events: %v", got)
	}
	// Cy was queued behind bob, so cy's position moved.
	cy := machineEvents(cyS, 1500*time.Millisecond)
	if len(cy) != 1 || !strings.Contains(cy[0], `"state":"queued"`) {
		t.Fatalf("cy events: %v", cy)
	}
	if _, lab := u["cy"].current(t); lab["queue_position"] != float64(1) {
		t.Fatalf("cy position: %v", lab)
	}
	// Nothing of ada's changed, and a repeat is a 204 with no second event.
	if _, lab := u["ada"].current(t); lab["state"] != "preparing" {
		t.Fatalf("ada: %v", lab)
	}
	if code, _ := u["bob"].cancel(); code != 204 {
		t.Fatalf("repeat after end: %d", code)
	}
	if n := stoppedEvents(t, "1002"); n != "1" || len(machineEvents(bobS, 500*time.Millisecond)) != 0 {
		t.Fatalf("repeat wrote lab.stopped %s or notified", n)
	}
}

func TestLabsCancelPreparingStopsAndIsIdempotent(t *testing.T) {
	hostedLabs(t, 10, 8)
	u := labFixture(t, "ada", "bob")
	_, m := u["ada"].start("foundations/a", "")
	id := labOf(t, m)["id"].(string)
	_, m = u["bob"].start("foundations/a", "")
	bobLab := labOf(t, m)["id"].(string)
	adaS := openMachineStream(t, "ada")

	code, out := u["ada"].cancel()
	if lab := labOf(t, out); code != 202 || lab["id"] != id || lab["state"] != "stopping" || lab["end_reason"] != "canceled" || lab["ended_at"] != nil {
		t.Fatalf("cancel preparing: %d %v", code, out)
	}
	if got := machineRow(t, id); got != "stopping/canceled/false" {
		t.Fatalf("row: %s", got)
	}
	got := machineEvents(adaS, 1500*time.Millisecond)
	if len(got) != 1 || got[0] != `{"id":"`+id+`","state":"stopping"}` {
		t.Fatalf("events: %v", got)
	}
	// lab.stopped waits for the destroy (the worker, PR 17).
	if n := stoppedEvents(t, "1001"); n != "0" {
		t.Fatalf("lab.stopped before the destroy: %s", n)
	}
	// A repeat answers the stopping lab again and changes nothing.
	asOwner(t, "UPDATE machines SET updated_at = '2020-01-01' WHERE id = '"+id+"'")
	code, out = u["ada"].cancel()
	if lab := labOf(t, out); code != 202 || lab["id"] != id || lab["state"] != "stopping" {
		t.Fatalf("repeat: %d %v", code, out)
	}
	if got := strings.TrimSpace(asOwner(t, "SELECT updated_at < '2021-01-01' FROM machines WHERE id = '"+id+"'")); got != "t" {
		t.Fatalf("repeat rewrote the row")
	}
	if len(machineEvents(adaS, 500*time.Millisecond)) != 0 {
		t.Fatal("repeat notified")
	}
	// Bob's lab is untouched, and the next start for ada is not blocked by the teardown.
	if got := machineRow(t, bobLab); got != "preparing//false" {
		t.Fatalf("bob row: %s", got)
	}
	if code, _ := u["ada"].start("foundations/a", ""); code != 202 {
		t.Fatalf("restart: %d", code)
	}
}

func TestLabsCancelWithNothingActive(t *testing.T) {
	hostedLabs(t, 10, 8)
	u := labFixture(t, "ada", "bob")
	u["bob"].start("foundations/a", "")
	if code, _ := u["ada"].cancel(); code != 204 {
		t.Fatalf("no lab: %d", code)
	}
	// An ended lab is nothing to cancel either.
	endedLab(t, "foundations/a", "destroyed", "expired", 2)
	if code, _ := u["ada"].cancel(); code != 204 {
		t.Fatalf("ended lab: %d", code)
	}
	if n := strings.TrimSpace(asOwner(t, "SELECT count(*) FROM machines WHERE state = 'preparing'")); n != "1" {
		t.Fatalf("bob's lab changed: %s", n)
	}
}

func TestLabsCancelCredentials(t *testing.T) {
	hostedLabs(t, 10, 8)
	u := labFixture(t, "ada")
	ada := u["ada"]
	ada.start("foundations/a", "")
	if code, _ := ada.c.call(http.MethodDelete, "/v1/labs/current", "", nil); code != 401 {
		t.Fatalf("anonymous: %d", code)
	}
	b := newBrowser(t)
	if resp := b.signIn("ada", "", "age=on&terms=on", false); resp.Header.Get("Location") != "/app" {
		t.Fatal("cookie sign-in")
	}
	if code, body := b.del("/v1/labs/current", false); code != 403 || !strings.Contains(body, "csrf_rejected") {
		t.Fatalf("no csrf: %d %s", code, body)
	}
	if n := strings.TrimSpace(asOwner(t, "SELECT count(*) FROM machines WHERE state = 'preparing'")); n != "1" {
		t.Fatalf("a refused cancel changed the row: %s", n)
	}
	if code, body := b.del("/v1/labs/current", true); code != 202 || !strings.Contains(body, `"state":"stopping"`) {
		t.Fatalf("cookie cancel: %d %s", code, body)
	}
}

func TestLabsRefusedStartSendsNoMachineEvent(t *testing.T) {
	hostedLabs(t, 10, 8)
	u := labFixture(t, "ada")
	u["ada"].start("foundations/a", "")
	adaS := openMachineStream(t, "ada")
	machineEvents(adaS, 300*time.Millisecond)
	if code, m := u["ada"].start("foundations/b", ""); code != 409 || m["error"] != "lab_open" {
		t.Fatalf("second item: %d %v", code, m)
	}
	if got := machineEvents(adaS, 800*time.Millisecond); len(got) != 0 {
		t.Fatalf("a refused start sent %v", got)
	}
}
