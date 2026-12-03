//go:build integration

package server_test

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

// currentLab reads GET /v1/labs/current with a bearer and returns the lab object, nil for null.
func (u labUser) current(t *testing.T) (int, map[string]any) {
	t.Helper()
	code, out := u.c.call(http.MethodGet, "/v1/labs/current", u.tok, nil)
	var m struct{ Lab map[string]any }
	if json.Unmarshal([]byte(out), &m) != nil && code == 200 {
		t.Fatalf("current body: %q", out)
	}
	return code, m.Lab
}

// endedLab inserts an ended or failed lab row for ada's learner, minutes ago.
func endedLab(t *testing.T, item, state, reason string, minutesAgo int) {
	t.Helper()
	asOwner(t, "INSERT INTO machines (org_id, learner_id, kind, item_id, state, end_reason, ended_at, created_at) "+
		"SELECT org_id, id, 'lab', '"+item+"', '"+state+"', '"+reason+"', now() - interval '"+strconv.Itoa(minutesAgo)+" minutes', now() - interval '"+strconv.Itoa(minutesAgo+5)+" minutes' FROM learners WHERE github_id = 1001")
}

func TestLabsCurrentIsTheCallersOwnLab(t *testing.T) {
	hostedLabs(t, 10, 8)
	u := labFixture(t, "ada", "bob")
	ada, bob := u["ada"], u["bob"]
	if code, lab := ada.current(t); code != 200 || lab != nil {
		t.Fatalf("no lab yet: %d %v", code, lab)
	}
	_, m := ada.start("foundations/a", "")
	started := labOf(t, m)
	code, lab := ada.current(t)
	if code != 200 || lab["id"] != started["id"] || lab["state"] != "preparing" || lab["item_title"] != "Find the log" {
		t.Fatalf("ada current: %d %v", code, lab)
	}
	// Another learner never sees it, with or without a lab of their own.
	if code, lab := bob.current(t); code != 200 || lab != nil {
		t.Fatalf("bob sees %d %v", code, lab)
	}
	_, m = bob.start("foundations/a", "")
	if _, lab := bob.current(t); lab == nil || lab["id"] == started["id"] {
		t.Fatalf("bob current: %v", lab)
	}
	if _, lab := ada.current(t); lab["id"] != started["id"] {
		t.Fatalf("ada current after bob: %v", lab)
	}
	// A cookie session reads the same lab.
	b := newBrowser(t)
	if resp := b.signIn("ada", "", "age=on&terms=on", false); resp.Header.Get("Location") != "/app" {
		t.Fatal("cookie sign-in")
	}
	if code, body := b.getJSON("/v1/labs/current"); code != 200 || !strings.Contains(body, `"id":"`+started["id"].(string)+`"`) {
		t.Fatalf("cookie: %d %s", code, body)
	}
	if code, _ := ada.c.call(http.MethodGet, "/v1/labs/current", "", nil); code != 401 {
		t.Fatalf("anonymous: %d", code)
	}
}

func TestLabsCurrentRecentOutcomeAndPriority(t *testing.T) {
	hostedLabs(t, 10, 8)
	ada := labFixture(t, "ada")["ada"]
	endedLab(t, "foundations/a", "destroyed", "stopped", 30)
	if _, lab := ada.current(t); lab != nil {
		t.Fatalf("a lab ended 30 minutes ago is shown: %v", lab)
	}
	endedLab(t, "foundations/a", "destroyed", "expired", 8)
	endedLab(t, "foundations/b", "failed", "setup", 3)
	_, lab := ada.current(t)
	if lab["state"] != "failed" || lab["end_reason"] != "setup" || lab["item_id"] != "foundations/b" || lab["ended_at"] == nil {
		t.Fatalf("newest outcome: %v", lab)
	}
	// An active lab wins over a newer outcome.
	_, m := ada.start("foundations/a", "")
	if _, lab := ada.current(t); lab["id"] != labOf(t, m)["id"] || lab["state"] != "preparing" {
		t.Fatalf("active lab: %v", lab)
	}
	// A stopping row does not hide a new active lab either.
	asOwner(t, "UPDATE machines SET state = 'stopping', end_reason = 'stopped' WHERE learner_id IS NOT NULL AND state = 'preparing'")
	_, m = ada.start("foundations/b", "")
	if _, lab := ada.current(t); lab["id"] != labOf(t, m)["id"] {
		t.Fatalf("stopping hid the active lab: %v", lab)
	}
}

func TestLabsCurrentQueuePositionAndKeySkip(t *testing.T) {
	hostedLabs(t, 10, 1)
	u := labFixture(t, "ada", "bob", "cy")
	u["ada"].start("foundations/a", "")
	u["bob"].start("foundations/a", "")
	u["cy"].start("foundations/a", "")
	if _, lab := u["cy"].current(t); lab["state"] != "queued" || lab["queue_position"] != float64(2) || lab["expires_at"] != nil {
		t.Fatalf("cy: %v", lab)
	}
	if _, lab := u["bob"].current(t); lab["queue_position"] != float64(1) {
		t.Fatalf("bob: %v", lab)
	}
	asOwner(t, "UPDATE machines SET state = 'ready', step = 'setup', ready_at = now(), expires_at = now() + interval '90 minutes' "+
		"WHERE learner_id = (SELECT id FROM learners WHERE github_id = 1001)")
	_, lab := u["ada"].current(t)
	steps, _ := json.Marshal(lab["steps"])
	if lab["state"] != "ready" || lab["expires_at"] == nil || lab["queue_position"] != nil ||
		string(steps) != `[{"id":"machine","state":"done"},{"id":"boot","state":"done"},{"id":"setup","state":"done"},{"id":"key","state":"skipped"}]` {
		t.Fatalf("ready: %v", lab)
	}
	if lab["idle_stop_at"] == nil || lab["quota_ends_at"] != nil {
		t.Fatalf("ready hosted fields: %v", lab)
	}
	runner := strings.TrimSpace(asOwner(t, "SELECT runner_id FROM machines WHERE learner_id = (SELECT id FROM learners WHERE github_id = 1001)"))
	if ssh, ok := lab["ssh"].(map[string]any); ok && (ssh["user"] != runner || ssh["port"] == nil || ssh["host_key"] == "") {
		t.Fatalf("ssh block: %v", ssh)
	}
	asOwner(t, "UPDATE machines SET state = 'running', last_activity_at = now(), quota_ends_at = now() + interval '30 minutes' "+
		"WHERE learner_id = (SELECT id FROM learners WHERE github_id = 1001)")
	if _, lab = u["ada"].current(t); lab["state"] != "running" || lab["idle_stop_at"] == nil || lab["quota_ends_at"] == nil {
		t.Fatalf("running: %v", lab)
	}
}

// machineEvents reads the stream until `within` and returns the data of every `machine` event; other
// kinds (progress, inbox, heartbeat) are other producers' and are skipped.
func machineEvents(s *sseStream, within time.Duration) []string {
	var out []string
	end := time.After(within)
	for {
		select {
		case ev, ok := <-s.events:
			if !ok {
				return out
			}
			if ev.name == "machine" {
				out = append(out, ev.data)
			}
		case <-end:
			return out
		}
	}
}

func TestLabsStartNotifiesOnlyTheOwnersChannel(t *testing.T) {
	hostedLabs(t, 10, 8)
	u := labFixture(t, "ada", "bob")
	open := func(login string) *sseStream {
		b := newBrowser(t)
		if resp := b.signIn(login, "", "age=on&terms=on", false); resp.Header.Get("Location") != "/app" {
			t.Fatalf("%s sign-in", login)
		}
		s := openStream(t, apiURL(t), cookieOf(t, b))
		s.next("ready", 5*time.Second)
		return s
	}
	adaS, bobS := open("ada"), open("bob")
	_, m := u["ada"].start("foundations/a", "")
	id := labOf(t, m)["id"].(string)
	got := machineEvents(adaS, 1500*time.Millisecond)
	if len(got) != 1 || got[0] != `{"id":"`+id+`","state":"preparing"}` {
		t.Fatalf("ada machine events: %v", got)
	}
	if got := machineEvents(bobS, 500*time.Millisecond); len(got) != 0 {
		t.Fatalf("bob got ada's event: %v", got)
	}
	// A repeat start changes no row, so it sends nothing; a queued start says queued.
	u["ada"].start("foundations/a", "")
	if got := machineEvents(adaS, 500*time.Millisecond); len(got) != 0 {
		t.Fatalf("repeat notified: %v", got)
	}
	asOwner(t, "UPDATE system_flags SET value = to_jsonb(0) WHERE key = 'max_free_lab_machines'")
	_, m = u["bob"].start("foundations/a", "")
	got = machineEvents(bobS, 1500*time.Millisecond)
	if len(got) != 1 || !strings.Contains(got[0], `"state":"queued"`) || !strings.Contains(got[0], labOf(t, m)["id"].(string)) {
		t.Fatalf("bob queued event: %v", got)
	}
}
