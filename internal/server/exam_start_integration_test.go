//go:build integration

package server_test

import (
	"context"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kibanyadev/dojo/internal/catalog"
	"github.com/kibanyadev/dojo/internal/server/repo"
)

// Exam Start (design 3.13, PR 11): the variant draw, the snapshot, admission, R50 and the 409s of R61.

var confirm = map[string]any{"confirm_time": true}

func dbq(t *testing.T, sql string) string {
	t.Helper()
	return strings.TrimSpace(asOwner(t, sql))
}

func addVariant(t *testing.T, id, retired string) {
	t.Helper()
	asOwner(t, "INSERT INTO exam_variants (id, org_id, role_id, catalog_version, parts, rubrics, defend, bundle_key, bundle_sha256, bundle_bytes, retired_at) "+
		"SELECT '"+id+"', o.id, r.id, '"+ctVersion+"', '{\"ticket\":{\"body\":\"p\"}}'::jsonb, '{\"reply\":[\"SECRET-RUBRIC\"]}'::jsonb, '[\"a\",\"b\",\"c\"]'::jsonb, "+
		"'exams/"+id+"/"+examSHA+".tar.gz', '"+examSHA+"', 1, "+retired+" FROM orgs o, roles r WHERE o.slug = 'public' AND r.slug = 'support-l1'")
}

// preflightFor creates the learner's preflight attempt by test out and returns its id.
func preflightFor(t *testing.T, u labUser) string {
	t.Helper()
	code, out := u.exam(http.MethodPost, "/v1/exams/support-l1/attempts", map[string]any{"test_out": true})
	if code != 201 {
		t.Fatalf("preflight: %d %s", code, out)
	}
	return attemptOf(t, out).ID
}

func startExam(t *testing.T, u labUser) examAttempt {
	t.Helper()
	code, out := u.exam(http.MethodPost, "/v1/exams/current/start", confirm)
	if code != 202 {
		t.Fatalf("start: %d %s", code, out)
	}
	return attemptOf(t, out)
}

func variantOf(t *testing.T, attempt string) string {
	t.Helper()
	return dbq(t, "SELECT coalesce(variant_id, '') FROM exam_attempts WHERE id = '"+attempt+"'")
}

func TestExamStartDrawsSnapshotsAndAdmits(t *testing.T) {
	ada := examUsers(t, "ada")["ada"]
	id := preflightFor(t, ada)

	for name, body := range map[string]any{"no body": nil, "not confirmed": map[string]any{"confirm_time": false}, "unknown field": map[string]any{"confirm_time": true, "x": 1}} {
		if code, out := ada.exam(http.MethodPost, "/v1/exams/current/start", body); code != 400 || !strings.Contains(out, "bad_request") {
			t.Fatalf("%s: %d %s", name, code, out)
		}
	}
	if got := dbq(t, "SELECT (SELECT state FROM exam_attempts)||'/'||(SELECT count(*) FROM machines)"); got != "preflight/0" {
		t.Fatalf("a refused start wrote %s", got)
	}

	a := startExam(t, ada)
	if a.ID != id || a.State != "preparing" || a.Clock.StartedAt != nil || len(a.Preflight) != 0 {
		t.Fatalf("started: %+v", a)
	}
	if got := dbq(t, "SELECT state||'/'||variant_id||'/'||def_version||'/'||time_factor||'/'||(def_snapshot->>'duration_s')||'/'||(def_snapshot->>'pass_items')||'/'||"+
		"jsonb_array_length(def_snapshot->'items')||'/'||(def_snapshot->'variant'->>'bundle_sha256')||'/'||(def_snapshot->'variant'->>'id')||'/'||(def_snapshot::text LIKE '%SECRET-RUBRIC%') "+
		"FROM exam_attempts WHERE id = '"+id+"'"); got != "preparing/support-l1/day-01/"+ctVersion+"/1.0/10800/4/5/"+examSHA+"/support-l1/day-01/false" {
		t.Fatalf("attempt row: %s", got)
	}
	if got := dbq(t, "SELECT rubrics::text LIKE '%SECRET-RUBRIC%' FROM exam_attempt_rubrics WHERE attempt_id = '"+id+"'"); got != "t" {
		t.Fatalf("the rubrics were not copied: %q", got)
	}
	if got := dbq(t, "SELECT kind||'/'||state||'/'||(learner_id = (SELECT id FROM learners WHERE github_id = 1001))||'/'||(attempt_id = '"+id+"')||'/'||(runner_id IS NOT NULL)||'/'||(item_id IS NULL)||'/'||"+
		"(expires_at > now() + interval '9 minutes' AND expires_at < now() + interval '11 minutes')||'/'||(instance_id IS NULL) FROM machines"); got != "exam/preparing/true/true/true/true/true/true" {
		t.Fatalf("machine row: %s", got)
	}

	if code, out := ada.exam(http.MethodPost, "/v1/exams/current/start", confirm); code != 409 || !strings.Contains(out, "not_preflight") {
		t.Fatalf("second start: %d %s", code, out)
	}
	if n := dbq(t, "SELECT count(*) FROM machines"); n != "1" {
		t.Fatalf("%s machines after a repeat start", n)
	}
	if _, out := ada.exam(http.MethodGet, "/v1/exams/current", nil); attemptOf(t, out).State != "preparing" || strings.Contains(out, "SECRET-RUBRIC") {
		t.Fatalf("current: %s", out)
	}
	// With no attempt at all there is nothing to start.
	bob := examUsersExtra(t, "bob")
	if code, out := bob.exam(http.MethodPost, "/v1/exams/current/start", confirm); code != 409 || !strings.Contains(out, "not_preflight") {
		t.Fatalf("no attempt: %d %s", code, out)
	}
}

// examUsersExtra signs one more learner in after examUsers ran.
func examUsersExtra(t *testing.T, login string) labUser {
	t.Helper()
	resetLearners(t, labLogins[login])
	signUp(t, login)
	c := newCLIClient(t)
	return labUser{c, cliToken(t, c, login)}
}

func TestExamStartCopiesExtraTime(t *testing.T) {
	ada := examUsers(t, "ada")["ada"]
	asOwner(t, "UPDATE learners SET extra_time = true WHERE github_id = 1001")
	id := preflightFor(t, ada)
	startExam(t, ada)
	if got := dbq(t, "SELECT time_factor FROM exam_attempts WHERE id = '"+id+"'"); got != "1.5" {
		t.Fatalf("time_factor %s", got)
	}
}

func TestExamStartChecksEligibilityAgain(t *testing.T) {
	ada := examUsers(t, "ada")["ada"]
	passTickets(t)
	code, out := ada.exam(http.MethodPost, "/v1/exams/support-l1/attempts", map[string]any{})
	if code != 201 {
		t.Fatalf("preflight: %d %s", code, out)
	}
	asOwner(t, "DELETE FROM ticket_progress")
	code, out = ada.exam(http.MethodPost, "/v1/exams/current/start", confirm)
	if code != 403 || reasonCodes(t, out) != "tickets_left" {
		t.Fatalf("start: %d %s", code, out)
	}
	if got := dbq(t, "SELECT (SELECT state FROM exam_attempts)||'/'||(SELECT count(*) FROM machines)"); got != "preflight/0" {
		t.Fatalf("a refused start wrote: %s", got)
	}
}

func TestExamStartAdmission(t *testing.T) {
	us := examUsers(t, "ada", "bob")
	ada, bob := us["ada"], us["bob"]
	t.Cleanup(func() {
		asOwner(t, "UPDATE system_flags SET value = '10'::jsonb WHERE key = 'max_concurrent_machines'")
	})
	preflightFor(t, ada)
	preflightFor(t, bob)
	refused := func(why string) {
		t.Helper()
		code, out := ada.exam(http.MethodPost, "/v1/exams/current/start", confirm)
		if code != 503 || !strings.Contains(out, "exam_full") {
			t.Fatalf("%s: %d %s", why, code, out)
		}
		if got := dbq(t, "SELECT (SELECT state FROM exam_attempts WHERE learner_id = (SELECT id FROM learners WHERE github_id = 1001))||'/'||"+
			"(SELECT count(*) FROM machines WHERE learner_id = (SELECT id FROM learners WHERE github_id = 1001))"); got != "preflight/0" {
			t.Fatalf("%s wrote: %s", why, got)
		}
	}

	asOwner(t, "UPDATE system_flags SET value = '0'::jsonb WHERE key = 'max_exam_machines'")
	refused("no exam slots")
	asOwner(t, "UPDATE system_flags SET value = '1'::jsonb WHERE key = 'max_exam_machines'")
	startExam(t, bob)
	refused("the one slot taken")
	asOwner(t, "UPDATE system_flags SET value = '2'::jsonb WHERE key = 'max_exam_machines'")
	asOwner(t, "UPDATE system_flags SET value = '1'::jsonb WHERE key = 'max_concurrent_machines'")
	refused("the ceiling reached")
	asOwner(t, "UPDATE system_flags SET value = '2'::jsonb WHERE key = 'max_concurrent_machines'")
	// A stopping machine still holds its slot: bob's canceled machine counts until its destroy.
	if code, _ := bob.exam(http.MethodDelete, "/v1/exams/current", nil); code != 204 {
		t.Fatalf("cancel: %d", code)
	}
	if got := dbq(t, "SELECT state||'/'||end_reason FROM machines WHERE attempt_id IS NULL AND learner_id = (SELECT id FROM learners WHERE github_id = 1002)"); got != "stopping/canceled" {
		t.Fatalf("canceled row: %s", got)
	}
	if a := startExam(t, ada); a.State != "preparing" { // one slot is held by the stopping row, one is free
		t.Fatalf("started: %+v", a)
	}
}

// R49: an untaken variant first, a lost one counts as taken, then the one taken longest ago; a retired one never.
func TestExamStartDrawsByTheR49Rule(t *testing.T) {
	ada := examUsers(t, "ada")["ada"]
	addVariant(t, "support-l1/day-02", "NULL")
	addVariant(t, "support-l1/day-03", "now()")
	setLost := func(id string) {
		asOwner(t, "DELETE FROM machines")
		asOwner(t, "UPDATE exam_attempts SET state = 'lost', started_at = now() - interval '1 hour', deadline = now() + interval '2 hours', "+
			"lost_at = now(), access = 'closed' WHERE id = '"+id+"'")
	}
	var seen []string
	for i := 0; i < 3; i++ {
		id := preflightFor(t, ada)
		startExam(t, ada)
		v := variantOf(t, id)
		if v == "support-l1/day-03" {
			t.Fatal("a retired variant was drawn")
		}
		seen = append(seen, v)
		setLost(id)
	}
	if seen[0] == seen[1] {
		t.Fatalf("the second draw repeated a variant the learner lost: %v", seen)
	}
	if seen[2] != seen[0] {
		t.Fatalf("the third draw is %s, want %s, the one taken longest ago: %v", seen[2], seen[0], seen)
	}
}

const reloadVariant = "UPDATE exam_variants SET catalog_version = 'fedcba987654', rubrics = '{\"reply\":[\"NEW-RUBRIC\"]}'::jsonb, updated_at = now()"

// Issue 367: a catalog load that commits between the draw and the attempt update must not leave the old snapshot
// beside the new rubrics. The copy trigger refuses the update, and nothing is copied.
func TestExamRubricCopyRefusesAChangedVariant(t *testing.T) {
	ada := examUsers(t, "ada")["ada"]
	id := preflightFor(t, ada)
	q := repo.New(apiConn(t))
	var learner, role pgtype.UUID
	if err := learner.Scan(dbq(t, "SELECT id FROM learners WHERE username = 'ada'")); err != nil {
		t.Fatal(err)
	}
	if err := role.Scan(dbq(t, "SELECT id FROM roles WHERE slug = 'support-l1'")); err != nil {
		t.Fatal(err)
	}
	drawn, err := q.DrawExamVariant(context.Background(), repo.DrawExamVariantParams{RoleID: role, LearnerID: learner})
	if err != nil {
		t.Fatal(err)
	}
	asOwner(t, reloadVariant+" WHERE id = '"+drawn.ID+"'")
	t.Cleanup(func() {
		asOwner(t, "UPDATE exam_variants SET catalog_version = '"+ctVersion+"', rubrics = '{\"reply\":[\"SECRET-RUBRIC\"]}'::jsonb WHERE id = '"+drawn.ID+"'")
	})

	// The def version matches the reloaded row, so each case isolates one other comparison.
	for name, variant := range map[string]string{
		"catalog_version": `"catalog_version":"` + drawn.CatalogVersion + `","bundle_sha256":"` + drawn.BundleSha256 + `"`,
		"bundle_sha256":   `"catalog_version":"fedcba987654","bundle_sha256":"` + strings.Repeat("0", 64) + `"`,
	} {
		snap := `'{"catalog_version":"fedcba987654","variant":{` + variant + `}}'`
		out, err := psqlAs(t, "dojo_api", envExample(t, "DOJO_API_DB_PASSWORD"),
			"UPDATE exam_attempts SET state = 'preparing', variant_id = '"+drawn.ID+"', def_snapshot = "+snap+" WHERE id = '"+id+"'")
		if err == nil || !strings.Contains(out, "the variant changed since it was drawn") {
			t.Fatalf("the update with a stale %s: %v %q", name, err, out)
		}
	}
	if got := dbq(t, "SELECT (SELECT state FROM exam_attempts WHERE id = '"+id+"')||'/'||(SELECT count(*) FROM exam_attempt_rubrics)"); got != "preflight/0" {
		t.Fatalf("after the refusal: %s", got)
	}
}

// Issue 367, end to end: a load holds the variant row while Start draws it. The trigger waits for the load, sees
// the new row, refuses, and Start draws again: the snapshot and the copied rubrics come from the same version.
func TestExamStartRedrawsAfterACatalogLoad(t *testing.T) {
	ada := examUsers(t, "ada")["ada"]
	id := preflightFor(t, ada)
	t.Cleanup(func() {
		asOwner(t, "UPDATE exam_defs SET catalog_version = '"+ctVersion+"'")
		asOwner(t, "UPDATE exam_variants SET catalog_version = '"+ctVersion+"', rubrics = '{\"reply\":[\"SECRET-RUBRIC\"]}'::jsonb")
	})

	done := make(chan error, 1)
	go func() {
		_, err := psqlAs(t, "dojo", envExample(t, "POSTGRES_PASSWORD"),
			"BEGIN; UPDATE exam_defs SET catalog_version = 'fedcba987654'; "+reloadVariant+"; SELECT pg_sleep(3); COMMIT")
		done <- err
	}()
	// The load holds the variant row once its session reaches pg_sleep.
	for end := time.Now().Add(10 * time.Second); dbq(t, "SELECT count(*) FROM pg_stat_activity WHERE state = 'active' AND query LIKE '%pg_sleep(3)%' AND pid <> pg_backend_pid()") != "1"; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the load never started")
		}
	}
	startExam(t, ada)
	if err := <-done; err != nil {
		t.Fatalf("the load: %v", err)
	}
	if got := dbq(t, "SELECT (def_snapshot->'variant'->>'catalog_version')||'/'||(SELECT rubrics::text FROM exam_attempt_rubrics WHERE attempt_id = a.id) FROM exam_attempts a WHERE id = '"+id+"'"); got != `fedcba987654/{"reply": ["NEW-RUBRIC"]}` {
		t.Fatalf("snapshot and rubrics: %s", got)
	}
}

// startWaitSQL counts the sessions waiting on an advisory lock that already hold the attempt row lock Start took
// first; the API's workers take the same admission lock but never lock an exam attempt.
const startWaitSQL = "SELECT count(*) FROM pg_stat_activity a WHERE a.wait_event_type = 'Lock' AND a.wait_event = 'advisory' " +
	"AND EXISTS (SELECT 1 FROM pg_locks l WHERE l.pid = a.pid AND l.granted AND l.locktype = 'relation' AND l.relation = 'exam_attempts'::regclass)"

// Issue 396: a catalog load that commits after Start read the exam def and before it draws the variant must not
// leave the old def values beside the new variant. Start holds at the admission lock after the def read; the load
// commits there, and the snapshot must still come from one version.
func TestExamStartSnapshotsOneCatalogVersion(t *testing.T) {
	ada := examUsers(t, "ada")["ada"]
	id := preflightFor(t, ada)
	t.Cleanup(func() {
		asOwner(t, "UPDATE exam_defs SET catalog_version = '"+ctVersion+"', pass_items = 4")
		asOwner(t, "UPDATE exam_variants SET catalog_version = '"+ctVersion+"', rubrics = '{\"reply\":[\"SECRET-RUBRIC\"]}'::jsonb")
	})

	ctx := context.Background()
	hold := apiConn(t)
	tx, err := hold.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(4, 0)"); err != nil {
		t.Fatal(err)
	}
	type reply struct {
		code int
		out  string
	}
	done := make(chan reply, 1)
	go func() {
		code, out := ada.exam(http.MethodPost, "/v1/exams/current/start", confirm)
		done <- reply{code, out}
	}()
	for end := time.Now().Add(10 * time.Second); dbq(t, startWaitSQL) != "1"; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("Start never reached the admission lock")
		}
	}
	asOwner(t, "UPDATE exam_defs SET catalog_version = 'fedcba987654', pass_items = 3; "+reloadVariant)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if r := <-done; r.code != 202 {
		t.Fatalf("start: %d %s", r.code, r.out)
	}
	if got := dbq(t, "SELECT (def_snapshot->>'catalog_version')||'/'||(def_snapshot->'variant'->>'catalog_version')||'/'||(def_snapshot->>'pass_items')||'/'||def_version FROM exam_attempts WHERE id = '"+id+"'"); got != "fedcba987654/fedcba987654/3/fedcba987654" {
		t.Fatalf("snapshot def and variant: %s", got)
	}
}

// Issue 396: the copy trigger also refuses a snapshot whose def came from another load than the variant row.
func TestExamRubricCopyRefusesAnOldDefVersion(t *testing.T) {
	ada := examUsers(t, "ada")["ada"]
	id := preflightFor(t, ada)
	row := strings.Split(dbq(t, "SELECT id||' '||catalog_version||' '||bundle_sha256 FROM exam_variants LIMIT 1"), " ")
	vid, ver, sha := row[0], row[1], row[2]
	snap := `'{"catalog_version":"fedcba987654","variant":{"catalog_version":"` + ver + `","bundle_sha256":"` + sha + `"}}'`
	out, err := psqlAs(t, "dojo_api", envExample(t, "DOJO_API_DB_PASSWORD"),
		"UPDATE exam_attempts SET state = 'preparing', variant_id = '"+vid+"', def_snapshot = "+snap+" WHERE id = '"+id+"'")
	if err == nil || !strings.Contains(out, "the variant changed since it was drawn") {
		t.Fatalf("the update with an old def version: %v %q", err, out)
	}
}

func TestExamStartBreaksTiesAtRandom(t *testing.T) {
	examUsers(t, "ada")
	addVariant(t, "support-l1/day-02", "NULL")
	q := repo.New(apiConn(t))
	var learner, role pgtype.UUID
	if err := learner.Scan(dbq(t, "SELECT id FROM learners WHERE username = 'ada'")); err != nil {
		t.Fatal(err)
	}
	if err := role.Scan(dbq(t, "SELECT id FROM roles WHERE slug = 'support-l1'")); err != nil {
		t.Fatal(err)
	}
	// The draw itself, not the HTTP route: two untaken variants tie, and 200 draws miss one with chance 2^-199.
	got := map[string]bool{}
	for i := 0; i < 200; i++ {
		v, err := q.DrawExamVariant(context.Background(), repo.DrawExamVariantParams{RoleID: role, LearnerID: learner})
		if err != nil {
			t.Fatal(err)
		}
		got[v.ID] = true
	}
	if len(got) != 2 {
		t.Fatalf("200 draws between two untaken variants gave only %v", got)
	}
}

// R50 and R67: a machine that ends while the attempt is preparing sends it back to preflight, and the next Start
// keeps the variant and the snapshot.
func TestExamStartAfterTheMachineFailed(t *testing.T) {
	ctx := context.Background()
	ada := examUsers(t, "ada")["ada"]
	store, err := repo.Open(ctx, apiDBURL(t))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	id := preflightFor(t, ada)
	startExam(t, ada)
	snap := dbq(t, "SELECT def_snapshot::text FROM exam_attempts WHERE id = '"+id+"'")

	lease := func(state string) repo.MachineLease {
		t.Helper()
		asOwner(t, "UPDATE machines SET lease_until = now() - interval '1 second' WHERE attempt_id = '"+id+"' AND state = '"+state+"'")
		ls, err := store.LeaseMachines(ctx, 10)
		if err != nil || len(ls) != 1 {
			t.Fatalf("lease: %v %v", ls, err)
		}
		return ls[0]
	}
	l := lease("preparing")
	if l.Kind != "exam" || uuid.UUID(l.AttemptID.Bytes).String() != id {
		t.Fatalf("the lease of an exam row: %+v", l)
	}
	if ok, err := store.FailMachine(ctx, l, "setup", "setup.sh exited with code 1"); err != nil || !ok {
		t.Fatalf("fail: %v %v", ok, err)
	}
	if got := dbq(t, "SELECT state||'/'||(variant_id IS NOT NULL)||'/'||(def_snapshot IS NOT NULL)||'/'||(started_at IS NULL) FROM exam_attempts WHERE id = '"+id+"'"); got != "preflight/true/true/true" {
		t.Fatalf("attempt after the failure: %s", got)
	}
	if got := dbq(t, "SELECT state||'/'||end_reason FROM machines WHERE attempt_id = '"+id+"'"); got != "stopping/setup" {
		t.Fatalf("machine after the failure: %s", got)
	}
	// Another work day appears; the attempt keeps the one it took. The failed machine still holds its slot.
	addVariant(t, "support-l1/day-02", "NULL")
	if code, out := ada.exam(http.MethodPost, "/v1/exams/current/start", confirm); code != 503 || !strings.Contains(out, "exam_full") {
		t.Fatalf("start while the old machine is stopping: %d %s", code, out)
	}
	slot := func() string {
		_, out := ada.exam(http.MethodGet, "/v1/exams/current", nil)
		return lineStatus(attemptOf(t, out), "exam_slot")
	}
	if got := slot(); got != "failed" {
		t.Fatalf("exam_slot while the old machine is stopping: %s", got)
	}
	end, err := store.EndMachine(ctx, lease("stopping"))
	if err != nil || !end.Ended || end.State != "failed" {
		t.Fatalf("end: %+v %v", end, err)
	}
	if got := slot(); got != "ok" {
		t.Fatalf("exam_slot after the old machine ended: %s", got)
	}
	startExam(t, ada)
	if got := dbq(t, "SELECT def_snapshot::text FROM exam_attempts WHERE id = '"+id+"'"); got != snap {
		t.Fatalf("the snapshot changed:\n%s\n%s", snap, got)
	}
	if got := dbq(t, "SELECT variant_id||'/'||state FROM exam_attempts WHERE id = '"+id+"'"); got != "support-l1/day-01/preparing" {
		t.Fatalf("second start: %s", got)
	}
	if got := dbq(t, "SELECT string_agg(state, ',' ORDER BY created_at) FROM machines WHERE attempt_id = '"+id+"'"); got != "failed,preparing" {
		t.Fatalf("machines: %s", got)
	}
}

// R61: the learner holds one machine.
func TestExamStartAndLabsRefuseEachOther(t *testing.T) {
	ada := examUsers(t, "ada")["ada"]
	hostedLabs(t, 10, 8)
	asOwner(t, "UPDATE system_flags SET value = '2'::jsonb WHERE key = 'max_exam_machines'")
	id := preflightFor(t, ada)

	// A preflight attempt does not hold the machine: a lab starts, and then the exam Start is lab_open.
	if code, m := ada.start("foundations/a", ""); code != 202 {
		t.Fatalf("lab with a preflight attempt: %d %v", code, m)
	}
	code, out := ada.exam(http.MethodPost, "/v1/exams/current/start", confirm)
	if code != 409 || !strings.Contains(out, "lab_open") {
		t.Fatalf("exam start with a lab: %d %s", code, out)
	}
	if got := dbq(t, "SELECT (SELECT state FROM exam_attempts WHERE id = '"+id+"')||'/'||(SELECT count(*) FROM machines WHERE kind = 'exam')"); got != "preflight/0" {
		t.Fatalf("a refused start wrote: %s", got)
	}
	if code, out := ada.cancel(); code != 202 {
		t.Fatalf("lab cancel: %d %s", code, out)
	}
	asOwner(t, "DELETE FROM machines")

	startExam(t, ada)
	for _, c := range []struct{ state, set string }{
		{"preparing", ""},
		{"running", "state = 'running', started_at = now(), deadline = now() + interval '3 hours'"},
		{"paused", "state = 'paused', paused_at = now()"},
	} {
		state := c.state
		if c.set != "" {
			asOwner(t, "UPDATE exam_attempts SET "+c.set+" WHERE id = '"+id+"'")
		}
		code, m := ada.start("foundations/a", "")
		if code != 409 || m["error"] != "exam_open" {
			t.Fatalf("lab with the attempt %s: %d %v", state, code, m)
		}
	}
	if n := dbq(t, "SELECT count(*) FROM machines WHERE kind = 'lab'"); n != "0" {
		t.Fatalf("a refused lab wrote %s rows", n)
	}
	// A submitted attempt has no machine left to hold (R46): labs open again.
	asOwner(t, "UPDATE exam_attempts SET state = 'submitted', paused_at = NULL, submitted_at = now() WHERE id = '"+id+"'")
	if code, m := ada.start("foundations/a", ""); code != 202 {
		t.Fatalf("lab after submit: %d %v", code, m)
	}
}

// GetExamRole reads the learner's own org: a role of another org is no role (404 on every exam route).
func TestExamRoutesIgnoreAnotherOrgsRole(t *testing.T) {
	ada := examUsers(t, "ada")["ada"]
	t.Cleanup(func() {
		asOwner(t, "DELETE FROM roles WHERE slug = 'other-org-role'")
		asOwner(t, "DELETE FROM orgs WHERE slug = 'other-org'")
	})
	asOwner(t, "INSERT INTO orgs (slug, name) VALUES ('other-org', 'Other')")
	asOwner(t, "INSERT INTO roles (org_id, slug, title, summary, kind, has_exam) SELECT id, 'other-org-role', 'Other', 's', 'role', true FROM orgs WHERE slug = 'other-org'")
	if code, out := ada.exam(http.MethodGet, "/v1/exams/other-org-role", nil); code != 404 || !strings.Contains(out, "not_found") {
		t.Fatalf("rules: %d %s", code, out)
	}
	if code, out := ada.exam(http.MethodPost, "/v1/exams/other-org-role/attempts", map[string]any{}); code != 404 {
		t.Fatalf("attempts: %d %s", code, out)
	}
}

// The real worker and runner: an exam Start reaches ready on an exam-kind container with the variant's setup.sh run,
// no lab events are written, and a cancel destroys the machine and deletes the attempt (R50, R51, R55).
func TestExamMachineWorkerPreparesAndCancels(t *testing.T) {
	ada := examUsers(t, "ada")["ada"]
	b, err := catalog.BuildExamBundle(os.DirFS("../catalog/testdata/catalog"), "support-l1/day-01")
	if err != nil {
		t.Fatal(err)
	}
	putExamBundle(t, b)
	asOwner(t, "UPDATE exam_variants SET bundle_key = '"+b.Key()+"', bundle_sha256 = '"+b.SHA256+"', bundle_bytes = "+strconv.Itoa(len(b.Data)))
	adaS := openMachineStream(t, "ada")

	dropQuietMachines(t)()
	endLiveMachines(t)
	asOwner(t, "DELETE FROM machines")
	asOwner(t, "UPDATE system_flags SET value = '0'::jsonb WHERE key = 'warm_pool_size'")
	t.Cleanup(func() {
		asOwner(t, "UPDATE system_flags SET value = '1'::jsonb WHERE key = 'warm_pool_size'")
		endLiveMachines(t)
		asOwner(t, "DELETE FROM machines")
	})
	id := preflightFor(t, ada)
	startExam(t, ada)

	row := func() string {
		return dbq(t, "SELECT state||'/'||coalesce(step, '') FROM machines WHERE attempt_id = '"+id+"'")
	}
	for end := time.Now().Add(180 * time.Second); row() != "ready/key"; time.Sleep(200 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("not ready in time: %s", dbq(t, "SELECT state, step, tries, failure_detail FROM machines WHERE attempt_id = '"+id+"'"))
		}
	}
	runner := dbq(t, "SELECT runner_id FROM machines WHERE attempt_id = '"+id+"'")
	name := "dojo-m-" + runner
	if got := scopeObjects(t, "container"); len(got) != 1 || got[0] != name {
		t.Fatalf("containers %v, want [%s]", got, name)
	}
	if out, err := exec.Command("docker", "inspect", "--format", `{{index .Config.Labels "dojo.kind"}}`, name).Output(); err != nil || strings.TrimSpace(string(out)) != "exam" {
		t.Fatalf("container kind %q %v", out, err)
	}
	if got := dockerExec(t, name, "cat", "/etc/exam-fixture/printer.conf"); !strings.Contains(got, "queue=stuck") {
		t.Fatalf("the exam setup.sh did not run: %q", got)
	}
	if got := dbq(t, "SELECT (expires_at - ready_at)||'/'||key_authorized FROM machines WHERE attempt_id = '"+id+"'"); got != "00:30:00/false" {
		t.Fatalf("ready row: %s", got)
	}
	if n := dbq(t, "SELECT count(*) FROM events WHERE type LIKE 'lab.%'"); n != "0" {
		t.Fatalf("%s lab events for an exam machine", n)
	}
	if got := dbq(t, "SELECT state FROM exam_attempts WHERE id = '"+id+"'"); got != "preparing" {
		t.Fatalf("attempt: %s", got)
	}

	if code, out := ada.exam(http.MethodDelete, "/v1/exams/current", nil); code != 204 {
		t.Fatalf("cancel: %d %s", code, out)
	}
	for end := time.Now().Add(90 * time.Second); dbq(t, "SELECT string_agg(state||'/'||end_reason, ',') FROM machines") != "destroyed/canceled"; time.Sleep(200 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("not destroyed: %s", dbq(t, "SELECT state, end_reason FROM machines"))
		}
	}
	for _, kind := range []string{"container", "network", "volume"} {
		if got := scopeObjects(t, kind); len(got) != 0 {
			t.Fatalf("leftover %ss: %v", kind, got)
		}
	}
	if n := dbq(t, "SELECT count(*) FROM exam_attempts"); n != "0" {
		t.Fatalf("%s attempts after the cancel", n)
	}
	// The preflight attempt says preflight, the start and the four steps say preparing, the cancel says canceled.
	all := streamEvents(adaS, time.Second)
	var evs []string
	for _, ev := range all {
		if ev.name == "machine" {
			t.Errorf("a machine event reached the stream of an exam: %s", ev.data)
		}
		if ev.name == "exam" {
			evs = append(evs, ev.data)
		}
	}
	if len(evs) != 7 || !strings.Contains(evs[0], `"state":"preflight"`) || !strings.Contains(evs[6], `"state":"canceled"`) {
		t.Fatalf("exam events: %v", evs)
	}
	for _, ev := range evs {
		if !strings.Contains(ev, id) {
			t.Errorf("another attempt's event: %s", ev)
		}
	}
}

func examEvents(s *sseStream, within time.Duration) []string {
	var out []string
	for _, ev := range streamEvents(s, within) {
		if ev.name == "exam" {
			out = append(out, ev.data)
		}
	}
	return out
}

// streamEvents collects every event of any name until the stream closes or the window ends.
func streamEvents(s *sseStream, within time.Duration) []sseEvent {
	var out []sseEvent
	end := time.After(within)
	for {
		select {
		case ev, ok := <-s.events:
			if !ok {
				return out
			}
			out = append(out, ev)
		case <-end:
			return out
		}
	}
}

// R50 for the endings that do not come from the worker: the timers and the reconciler send a preparing attempt back
// to preflight in the same transaction, and leave a running one to the sweeper (R68).
func TestExamMachineEndingsReturnAPreparingAttempt(t *testing.T) {
	ctx := context.Background()
	us := examUsers(t, "ada", "bob")
	ada, bob := us["ada"], us["bob"]
	asOwner(t, "UPDATE system_flags SET value = '5'::jsonb WHERE key = 'max_exam_machines'")
	store, err := repo.Open(ctx, apiDBURL(t))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	adaID, bobID := preflightFor(t, ada), preflightFor(t, bob)
	startExam(t, ada)
	startExam(t, bob)
	live := func(attempt, state, extra string) {
		asOwner(t, "UPDATE machines SET state = '"+state+"', step = 'key', instance_id = 'inst-'||id, ready_at = now(), "+extra+" WHERE attempt_id = '"+attempt+"'")
	}
	got := func(attempt string) string {
		return dbq(t, "SELECT (SELECT state FROM exam_attempts WHERE id = '"+attempt+"')||'/'||(SELECT state||'/'||end_reason FROM machines WHERE attempt_id = '"+attempt+"')")
	}

	// A preparing row past its ten minutes (start_failed) and a ready row past its thirty (expired, R55).
	asOwner(t, "UPDATE machines SET expires_at = now() - interval '1 minute' WHERE attempt_id = '"+adaID+"'")
	live(bobID, "ready", "expires_at = now() - interval '1 minute'")
	ends, err := store.RunMachineTimers(ctx, 50)
	if err != nil || len(ends) != 2 {
		t.Fatalf("timers: %v %v", ends, err)
	}
	if g := got(adaID); g != "preflight/stopping/start_failed" {
		t.Fatalf("preparing timeout: %s", g)
	}
	if g := got(bobID); g != "preflight/stopping/expired" {
		t.Fatalf("expired while preparing: %s", g)
	}
	if n := dbq(t, "SELECT count(*) FROM exam_attempts WHERE variant_id IS NOT NULL AND def_snapshot IS NOT NULL"); n != "2" {
		t.Fatalf("the snapshots were lost: %s", n)
	}

	// A suspended learner's preparing exam ends the same way.
	asOwner(t, "DELETE FROM machines")
	startExam(t, ada)
	asOwner(t, "UPDATE learners SET suspended_at = now() WHERE github_id = 1001")
	if ends, err := store.RunMachineTimers(ctx, 50); err != nil || len(ends) != 1 {
		t.Fatalf("suspended: %v %v", ends, err)
	}
	if g := got(adaID); g != "preflight/stopping/suspended" {
		t.Fatalf("suspended: %s", g)
	}
	asOwner(t, "UPDATE learners SET suspended_at = NULL WHERE github_id = 1001")

	// A running attempt keeps its state: the machine ends and the sweeper decides (R68).
	asOwner(t, "DELETE FROM machines")
	startExam(t, ada)
	asOwner(t, "UPDATE exam_attempts SET state = 'running', started_at = now(), deadline = now() + interval '3 hours' WHERE id = '"+adaID+"'")
	live(adaID, "running", "expires_at = now() - interval '1 minute'")
	if ends, err := store.RunMachineTimers(ctx, 50); err != nil || len(ends) != 1 {
		t.Fatalf("running: %v %v", ends, err)
	}
	if g := got(adaID); g != "running/stopping/expired" {
		t.Fatalf("running attempt: %s", g)
	}

	// The reconciler's lost rows (R20) follow the same rule, and a pool row or a lab is untouched by it.
	asOwner(t, "DELETE FROM machines")
	asOwner(t, "UPDATE exam_attempts SET state = 'preflight', started_at = NULL, deadline = NULL WHERE id = '"+adaID+"'")
	startExam(t, ada)
	startExam(t, bob)
	for _, a := range []string{adaID, bobID} {
		live(a, "ready", "lease_until = NULL, expires_at = now() + interval '20 minutes', updated_at = now() - interval '1 hour'")
	}
	asOwner(t, "UPDATE exam_attempts SET state = 'running', started_at = now(), deadline = now() + interval '3 hours' WHERE id = '"+bobID+"'")
	only := strings.Fields(dbq(t, "SELECT string_agg(runner_id::text, ' ') FROM machines"))
	lost, err := store.LoseMachines(ctx, nil, time.Minute, only)
	if err != nil || len(lost) != 2 {
		t.Fatalf("lose: %v %v", lost, err)
	}
	if g := got(adaID); g != "preflight/failed/lost" {
		t.Fatalf("lost while preparing: %s", g)
	}
	if g := got(bobID); g != "running/failed/lost" {
		t.Fatalf("lost while running: %s", g)
	}
}
