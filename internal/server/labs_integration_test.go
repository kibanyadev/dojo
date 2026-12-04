//go:build integration

package server_test

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"

	"golang.org/x/crypto/ssh"
)

// hostedLabs opens the flag and sets the ceilings with the migration role, and puts everything back at the end.
func hostedLabs(t *testing.T, maxConcurrent, maxFree int) {
	t.Helper()
	quietMachines(t)
	set := func(open string, c, f int) {
		asOwner(t, "DELETE FROM machines")
		pool := "0" // no live pool refill under hand-moved rows; the pool step has its own tests
		if open == "false" {
			// Closing: the flag first, then the pool size, so the refill never sees it open with a pool of 1.
			asOwner(t, "UPDATE system_flags SET value = 'false'::jsonb WHERE key = 'hosted_labs_open'")
			pool = "1"
		}
		asOwner(t, "UPDATE system_flags SET value = '"+pool+"'::jsonb WHERE key = 'warm_pool_size'")
		// Lab tests count every machine for labs; the exam slots (R51) have their own tests, which set them.
		asOwner(t, "UPDATE system_flags SET value = '0'::jsonb WHERE key IN ('exam_warm_pool_size', 'max_exam_machines')")
		asOwner(t, "UPDATE system_flags SET value = '"+open+"'::jsonb WHERE key = 'hosted_labs_open'")
		asOwner(t, "UPDATE system_flags SET value = to_jsonb("+strconv.Itoa(c)+") WHERE key = 'max_concurrent_machines'")
		asOwner(t, "UPDATE system_flags SET value = to_jsonb("+strconv.Itoa(f)+") WHERE key = 'max_free_lab_machines'")
	}
	set("true", maxConcurrent, maxFree)
	t.Cleanup(func() {
		set("false", 10, 8)
		asOwner(t, "UPDATE system_flags SET value = '2'::jsonb WHERE key = 'max_exam_machines'")
	})
}

type labUser struct {
	c   *cliClient
	tok string
}

var labLogins = map[string]string{"ada": "1001", "bob": "1002", "cy": "1003"}

// labFixture seeds the catalog and signs the given learners in with one CLI token each.
func labFixture(t *testing.T, logins ...string) map[string]labUser {
	t.Helper()
	freshCatalog(t)
	seedCatalog(t)
	asOwner(t, "DELETE FROM events")
	t.Cleanup(func() { asOwner(t, "DELETE FROM events") })
	out := map[string]labUser{}
	for _, l := range logins {
		resetLearners(t, labLogins[l])
		signUp(t, l)
		c := newCLIClient(t)
		out[l] = labUser{c, cliToken(t, c, l)}
	}
	return out
}

func (u labUser) start(item string, key string) (int, map[string]any) {
	body := map[string]any{"item_id": item}
	if key != "" {
		body["ssh_public_key"] = key
	}
	code, out := u.c.call(http.MethodPost, "/v1/labs", u.tok, body)
	var m map[string]any
	_ = json.Unmarshal([]byte(out), &m)
	return code, m
}

func labOf(t *testing.T, m map[string]any) map[string]any {
	t.Helper()
	lab, ok := m["lab"].(map[string]any)
	if !ok {
		t.Fatalf("no lab in %v", m)
	}
	return lab
}

func newKey(t *testing.T) string {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	k, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(k))) + " ada@laptop"
}

func warmRow(t *testing.T, instance, ip string) string {
	t.Helper()
	return strings.Fields(asOwner(t, "INSERT INTO machines (kind, state, runner_id, instance_id, private_ip, ready_at, expires_at) "+
		"VALUES ('lab', 'warm', gen_random_uuid(), '"+instance+"', '"+ip+"', now() - interval '1 minute', now() + interval '1 hour') RETURNING id"))[0]
}

const startedEvents = "SELECT count(*) FROM events e JOIN learners l ON l.id = e.learner_id WHERE l.github_id = 1001 AND e.type = 'ticket.started' " +
	"AND e.payload->>'lab' = 'hosted' AND e.payload->>'item_id' = 'foundations/a' AND e.payload->>'catalog_version' = 'a1b2c3d4e5f6'"

func TestLabsClosedFlag(t *testing.T) {
	us := labFixture(t, "ada")
	asOwner(t, "UPDATE system_flags SET value = 'false'::jsonb WHERE key = 'hosted_labs_open'")
	if code, m := us["ada"].start("foundations/a", ""); code != 403 || m["error"] != "hosted_closed" {
		t.Fatalf("%d %v", code, m)
	}
	if n := asOwner(t, "SELECT count(*) FROM machines"); strings.TrimSpace(n) != "0" {
		t.Fatalf("rows: %s", n)
	}
}

func TestLabsValidation(t *testing.T) {
	hostedLabs(t, 10, 8)
	ada := labFixture(t, "ada")["ada"]
	for _, c := range []struct {
		item, key string
		code      int
		err       string
	}{
		{"nope/none", "", 404, "not_found"},
		{"foundations/q", "", 404, "not_found"}, // a quiz is no lab
		{"foundations/a", "ssh-rsa AAAA nope", 400, "invalid_key"},
	} {
		if code, m := ada.start(c.item, c.key); code != c.code || m["error"] != c.err {
			t.Fatalf("%s: %d %v", c.item, code, m)
		}
	}
	if code, _ := ada.c.call(http.MethodPost, "/v1/labs", ada.tok, map[string]any{}); code != 400 {
		t.Fatalf("no item_id: %d", code)
	}
	if n := strings.TrimSpace(asOwner(t, "SELECT count(*) FROM machines")); n != "0" {
		t.Fatalf("refusals wrote %s rows", n)
	}
}

func TestLabsFreshStartRepeatAndConflict(t *testing.T) {
	hostedLabs(t, 10, 8)
	ada := labFixture(t, "ada")["ada"]
	key, key2 := newKey(t), newKey(t)

	code, m := ada.start("foundations/a", key)
	lab := labOf(t, m)
	if code != 202 || lab["state"] != "preparing" || lab["from_pool"] != false || lab["item_title"] != "Find the log" || lab["queue_position"] != nil {
		t.Fatalf("start: %d %v", code, m)
	}
	row := asOwner(t, "SELECT state || ',' || (runner_id IS NOT NULL) || ',' || coalesce(step,'-') || ',' || (instance_id IS NULL) FROM machines WHERE learner_id IS NOT NULL")
	if strings.TrimSpace(row) != "preparing,true,-,true" {
		t.Fatalf("row: %q", row)
	}
	stored := "SELECT count(*) FROM cli_tokens t JOIN learners l ON l.id = t.learner_id WHERE l.github_id = 1001 AND t.ssh_public_key = '"
	if strings.TrimSpace(asOwner(t, stored+strings.Fields(key)[0]+" "+strings.Fields(key)[1]+"'")) != "1" {
		t.Fatal("the key was not stored without its comment")
	}
	if strings.TrimSpace(asOwner(t, startedEvents)) != "1" {
		t.Fatal("ticket.started missing")
	}

	// R5: same item returns the lab (200); no event, no key change, no new row.
	if code, m := ada.start("foundations/a", key2); code != 200 || labOf(t, m)["id"] != lab["id"] {
		t.Fatalf("repeat: %d %v", code, m)
	}
	// Another item is a 409 that names the open one; its key changes nothing either.
	if code, m := ada.start("foundations/b", key2); code != 409 || m["error"] != "lab_open" || m["item_id"] != "foundations/a" {
		t.Fatalf("conflict: %d %v", code, m)
	}
	if strings.TrimSpace(asOwner(t, stored+strings.Fields(key)[0]+" "+strings.Fields(key)[1]+"'")) != "1" ||
		strings.TrimSpace(asOwner(t, startedEvents)) != "1" || strings.TrimSpace(asOwner(t, "SELECT count(*) FROM machines")) != "1" {
		t.Fatal("a repeat or a refusal changed something")
	}
}

func TestLabsAbsorbWarmMachine(t *testing.T) {
	hostedLabs(t, 10, 8)
	ada := labFixture(t, "ada")["ada"]
	w := warmRow(t, "inst-absorb", "10.213.0.3")
	runner := strings.TrimSpace(asOwner(t, "SELECT runner_id FROM machines WHERE id = '"+w+"'"))

	code, m := ada.start("foundations/a", "")
	lab := labOf(t, m)
	if code != 202 || lab["from_pool"] != true || lab["id"] == w || lab["state"] != "preparing" {
		t.Fatalf("%d %v", code, m)
	}
	got := strings.TrimSpace(asOwner(t, "SELECT runner_id || ',' || instance_id || ',' || host(private_ip) || ',' || step FROM machines WHERE id = '"+lab["id"].(string)+"'"))
	if got != runner+",inst-absorb,10.213.0.3,boot" {
		t.Fatalf("learner row: %q", got)
	}
	pool := strings.TrimSpace(asOwner(t, "SELECT state || ',' || end_reason || ',' || (ended_at IS NOT NULL) || ',' || (runner_id IS NULL) || ',' || (instance_id IS NULL) || ',' || (private_ip IS NULL) FROM machines WHERE id = '"+w+"'"))
	if pool != "destroyed,absorbed,true,true,true,true" {
		t.Fatalf("pool row: %q", pool)
	}
}

func TestLabsQueueBehindCeilings(t *testing.T) {
	hostedLabs(t, 10, 1)
	us := labFixture(t, "ada", "bob", "cy")
	if code, m := us["ada"].start("foundations/a", ""); code != 202 || labOf(t, m)["state"] != "preparing" {
		t.Fatalf("ada: %d %v", code, m)
	}
	code, m := us["bob"].start("foundations/a", "")
	if code != 202 || labOf(t, m)["state"] != "queued" || labOf(t, m)["queue_position"] != float64(1) {
		t.Fatalf("bob: %d %v", code, m)
	}
	q := strings.TrimSpace(asOwner(t, "SELECT state || ',' || (runner_id IS NULL) || ',' || (queued_at IS NOT NULL) FROM machines m JOIN learners l ON l.id = m.learner_id WHERE l.github_id = 1002"))
	if q != "queued,true,true" {
		t.Fatalf("queued row: %q", q)
	}
	// Room appears, but nobody jumps the line: cy queues behind bob.
	asOwner(t, "UPDATE system_flags SET value = '8'::jsonb WHERE key = 'max_free_lab_machines'")
	if code, m := us["cy"].start("foundations/a", ""); code != 202 || labOf(t, m)["state"] != "queued" || labOf(t, m)["queue_position"] != float64(2) {
		t.Fatalf("cy: %d %v", code, m)
	}
	// Queued starts get ticket.started too (R19: admission writes no event).
	if n := strings.TrimSpace(asOwner(t, "SELECT count(*) FROM events WHERE type = 'ticket.started'")); n != "3" {
		t.Fatalf("ticket.started rows: %s", n)
	}
}

func TestLabsMachineCeilingQueuesWithNoWarmRow(t *testing.T) {
	hostedLabs(t, 1, 8)
	us := labFixture(t, "ada", "bob")
	ada, bob := us["ada"], us["bob"]
	asOwner(t, "INSERT INTO machines (kind, state, runner_id, expires_at) VALUES ('lab', 'creating', gen_random_uuid(), now() + interval '1 hour')")
	if code, m := ada.start("foundations/a", ""); code != 202 || labOf(t, m)["state"] != "queued" {
		t.Fatalf("%d %v", code, m)
	}
	// An expired warm row is not usable (R7): the start still queues.
	asOwner(t, "DELETE FROM machines; INSERT INTO machines (kind, state, runner_id, instance_id, private_ip, ready_at, expires_at) VALUES ('lab', 'warm', gen_random_uuid(), 'old', '10.213.0.9', now(), now() - interval '1 second')")
	if code, m := bob.start("foundations/a", ""); code != 202 || labOf(t, m)["state"] != "queued" {
		t.Fatalf("expired warm: %d %v", code, m)
	}
}

func TestLabsConcurrentStartsRespectWarmRowAndCeiling(t *testing.T) {
	hostedLabs(t, 1, 8)
	us := labFixture(t, "ada", "bob", "cy")
	w := warmRow(t, "inst-race", "10.213.0.4")
	type res struct {
		code int
		lab  map[string]any
	}
	out := make(chan res, 3)
	var wg sync.WaitGroup
	gate := make(chan struct{})
	for _, l := range []string{"ada", "bob", "cy"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-gate
			code, m := us[l].start("foundations/a", "")
			lab, _ := m["lab"].(map[string]any)
			out <- res{code, lab}
		}()
	}
	close(gate)
	wg.Wait()
	close(out)
	pool, queued := 0, 0
	for r := range out {
		if r.code != 202 {
			t.Fatalf("code %d", r.code)
		}
		switch {
		case r.lab["from_pool"] == true:
			pool++
		case r.lab["state"] == "queued":
			queued++
		}
	}
	if pool != 1 || queued != 2 {
		t.Fatalf("from pool %d, queued %d, want 1 and 2", pool, queued)
	}
	held := strings.TrimSpace(asOwner(t, "SELECT count(*) FROM machines WHERE state IN ('creating','warm','preparing','ready','running','paused','stopping','checking')"))
	absorbed := strings.TrimSpace(asOwner(t, "SELECT count(*) FROM machines WHERE id = '"+w+"' AND end_reason = 'absorbed'"))
	owners := strings.TrimSpace(asOwner(t, "SELECT count(*) FROM machines WHERE instance_id = 'inst-race'"))
	if held != "1" || absorbed != "1" || owners != "1" {
		t.Fatalf("held %s absorbed %s owners %s", held, absorbed, owners)
	}
}

func TestLabsBudget(t *testing.T) {
	hostedLabs(t, 10, 8)
	ada := labFixture(t, "ada")["ada"]
	for i := 0; i < 5; i++ {
		if code, _ := ada.start("foundations/a", ""); code != 202 && code != 200 {
			t.Fatalf("start %d: %d", i, code)
		}
	}
	code, out := ada.c.call(http.MethodPost, "/v1/labs", ada.tok, map[string]any{"item_id": "foundations/a"})
	if code != 429 || !strings.Contains(out, "rate_limited") {
		t.Fatalf("sixth: %d %s", code, out)
	}
}

func TestLabsPracticeItemProjects(t *testing.T) {
	hostedLabs(t, 10, 8)
	ada := labFixture(t, "ada")["ada"]
	asOwner(t, "INSERT INTO catalog_items (id, org_id, kind, position, title, est_minutes, brief, hints, bundle_key, bundle_sha256, bundle_bytes, catalog_version, difficulty) "+
		"SELECT 'practice/disk-full', id, 'practice', 1, 'Disk full', 10, 'brief', ARRAY['h'], 'bundles/p.tar.gz', repeat('a', 64), 100, 'a1b2c3d4e5f6', 'easy' FROM orgs WHERE slug = 'public'")
	if code, m := ada.start("practice/disk-full", ""); code != 202 || labOf(t, m)["state"] != "preparing" {
		t.Fatalf("%d %v", code, m)
	}
	got := strings.TrimSpace(asOwner(t, "SELECT p.state || ',' || p.lab || ',' || p.lab_state FROM ticket_progress p JOIN learners l ON l.id = p.learner_id WHERE l.github_id = 1001 AND p.item_id = 'practice/disk-full'"))
	if got != "started,hosted,starting" {
		t.Fatalf("progress: %q", got)
	}
}

type labAnswer struct {
	code int
	body map[string]any
}

// parallelStarts fires every start at once behind a gate and returns the answers.
func parallelStarts(starts []func() (int, map[string]any)) []labAnswer {
	out := make([]labAnswer, len(starts))
	var wg sync.WaitGroup
	gate := make(chan struct{})
	for i, f := range starts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-gate
			code, m := f()
			out[i] = labAnswer{code, m}
		}()
	}
	close(gate)
	wg.Wait()
	return out
}

// With no warm row and room for one machine, parallel starts by different learners admit exactly one and
// queue the rest at distinct positions. Without the class 4 lock every one of them reads held = 0.
func TestLabsClass4LockSerializesAdmission(t *testing.T) {
	hostedLabs(t, 1, 8)
	us := labFixture(t, "ada", "bob", "cy")
	var starts []func() (int, map[string]any)
	for _, l := range []string{"ada", "bob", "cy"} {
		starts = append(starts, func() (int, map[string]any) { return us[l].start("foundations/a", "") })
	}
	preparing, positions := 0, map[float64]bool{}
	for _, a := range parallelStarts(starts) {
		if a.code != 202 {
			t.Fatalf("code %d %v", a.code, a.body)
		}
		lab := labOf(t, a.body)
		if lab["state"] == "preparing" {
			preparing++
		} else if p, ok := lab["queue_position"].(float64); ok {
			positions[p] = true
		}
	}
	if preparing != 1 || len(positions) != 2 || !positions[1] || !positions[2] {
		t.Fatalf("preparing %d, queue positions %v, want 1 and {1,2}", preparing, positions)
	}
	if held := strings.TrimSpace(asOwner(t, "SELECT count(*) FROM machines WHERE state = 'preparing'")); held != "1" {
		t.Fatalf("held %s", held)
	}
}

// One learner starting in parallel gets exactly one 202; the rest see their lab (200) or a 409.
func TestLabsSameLearnerParallelStarts(t *testing.T) {
	hostedLabs(t, 10, 8)
	ada := labFixture(t, "ada")["ada"]
	var starts []func() (int, map[string]any)
	for _, item := range []string{"foundations/a", "foundations/a", "foundations/b", "foundations/b"} {
		starts = append(starts, func() (int, map[string]any) { return ada.start(item, "") })
	}
	created := 0
	for _, a := range parallelStarts(starts) {
		switch a.code {
		case 202:
			created++
		case 200, 409:
		default:
			t.Fatalf("code %d %v", a.code, a.body)
		}
	}
	active := strings.TrimSpace(asOwner(t, "SELECT count(*) FROM machines WHERE state IN ('queued','preparing','ready','running','paused')"))
	events := strings.TrimSpace(asOwner(t, "SELECT count(*) FROM events WHERE type = 'ticket.started'"))
	if created != 1 || active != "1" || events != "1" {
		t.Fatalf("202s %d, active rows %s, ticket.started %s", created, active, events)
	}
}

// R20: a stopping machine still counts against both ceilings, so it can never free a slot it does not have.
func TestLabsStoppingRowsCountTowardTheCeilings(t *testing.T) {
	hostedLabs(t, 1, 8)
	us := labFixture(t, "ada", "bob")
	asOwner(t, "INSERT INTO machines (kind, state, runner_id, instance_id, end_reason, expires_at) VALUES ('lab', 'stopping', gen_random_uuid(), 'dying', 'rotated', now())")
	if code, m := us["ada"].start("foundations/a", ""); code != 202 || labOf(t, m)["state"] != "queued" {
		t.Fatalf("machine ceiling: %d %v", code, m)
	}

	hostedLabs(t, 10, 1)
	asOwner(t, "INSERT INTO machines (org_id, learner_id, kind, item_id, state, runner_id, instance_id, end_reason, expires_at) "+
		"SELECT org_id, id, 'lab', 'foundations/b', 'stopping', gen_random_uuid(), 'dying2', 'stopped', now() FROM learners WHERE github_id = 1002")
	if code, m := us["ada"].start("foundations/a", ""); code != 202 || labOf(t, m)["state"] != "queued" {
		t.Fatalf("free lab ceiling: %d %v", code, m)
	}
}
