//go:build integration

package server_test

import (
	"strings"
	"testing"
	"time"
)

const attemptRubrics = `{"reply":["r1","r2"]}`

// attemptFixture creates the et-role exam, one variant and one learner, and removes them (attempts first) at
// the end. It returns the learner id.
func attemptFixture(t *testing.T) string {
	t.Helper()
	quietExam(t)
	clean := func() {
		asOwner(t, "DELETE FROM exam_attempts WHERE role_id IN (SELECT id FROM roles WHERE slug LIKE 'et-%')")
	}
	clean()
	examFixtureCleanup(t)
	t.Cleanup(clean)
	asOwner(t, "INSERT INTO roles (org_id, slug, title, summary, kind, has_exam) SELECT id, 'et-role', 'T', 's', 'role', true FROM orgs WHERE slug = 'public'")
	asOwner(t, "INSERT INTO exam_variants (id, org_id, role_id, catalog_version, parts, rubrics, defend, bundle_key, bundle_sha256, bundle_bytes) "+
		"SELECT 'et-role/day-01', o.id, r.id, '"+ctVersion+"', '{}'::jsonb, '"+attemptRubrics+"'::jsonb, '[\"a\",\"b\",\"c\"]'::jsonb, "+
		"'exams/et-role/day-01/"+examSHA+".tar.gz', '"+examSHA+"', 1 FROM orgs o, roles r WHERE o.slug = 'public' AND r.slug = 'et-role'")
	return machinesLearner(t)
}

// attempt inserts an attempt of the learner as the migration role; cols and vals follow org_id, learner_id, role_id.
func attempt(l, cols, vals string) string {
	if cols != "" {
		cols, vals = ", "+cols, ", "+vals
	}
	return "INSERT INTO exam_attempts (org_id, learner_id, role_id" + cols + ") SELECT l.org_id, l.id, r.id" + vals +
		" FROM learners l, roles r WHERE l.id = '" + l + "' AND r.slug = 'et-role'"
}

const (
	snap     = "'et-role/day-01', '{\"items\":[{\"code\":\"fixes\",\"kind\":\"machine\"},{\"code\":\"reply\",\"kind\":\"rubric\"},{\"code\":\"brief\",\"kind\":\"rubric\"}],\"pass_items\":2}'::jsonb"
	snapCols = "variant_id, def_snapshot"
)

func TestExamAttemptsFlagsAndExtraTime(t *testing.T) {
	got := asOwner(t, "SELECT string_agg(key || '=' || value::text, ',' ORDER BY key) FROM system_flags WHERE key IN "+
		"('max_exam_machines','exam_warm_pool_size','min_cli_version')")
	if want := `exam_warm_pool_size=0,max_exam_machines=2,min_cli_version="0.0.0"`; got != want {
		t.Fatalf("flags: %q, want %q", got, want)
	}
	l := machinesLearner(t)
	if got := asOwner(t, "SELECT extra_time FROM learners WHERE id = '"+l+"'"); got != "f" {
		t.Fatalf("extra_time default: %q", got)
	}
}

func TestExamAttemptsChecks(t *testing.T) {
	l := attemptFixture(t)

	// Defaults of a fresh attempt.
	id := strings.Fields(asOwner(t, attempt(l, "", "")+" RETURNING id"))[0]
	if got := asOwner(t, "SELECT state||'/'||access||'/'||time_factor||'/'||paused_s||'/'||pause_used||'/'||grade_status||'/'||(result IS NULL) FROM exam_attempts WHERE id = '"+id+"'"); got != "preflight/open/1.0/0/false/pending/true" {
		t.Fatalf("defaults: %q", got)
	}
	asOwner(t, "DELETE FROM exam_attempts WHERE id = '"+id+"'")

	rejects(t, "state", attempt(l, "state, started_at, deadline, "+snapCols, "'bogus', now(), now(), "+snap), "exam_attempts_state_check")
	rejects(t, "access", attempt(l, "access", "'half'"), "exam_attempts_access_check")
	rejects(t, "time_factor", attempt(l, "time_factor", "1.2"), "exam_attempts_time_factor_check")
	rejects(t, "submit_reason", attempt(l, "submit_reason", "'other'"), "exam_attempts_submit_reason_check")
	rejects(t, "result", attempt(l, "result", "'maybe'"), "exam_attempts_result_check")
	rejects(t, "grade_status", attempt(l, "grade_status", "'x'"), "exam_attempts_grade_status_check")
	rejects(t, "paused_s negative", attempt(l, "paused_s", "-1"), "exam_attempts_paused_s_check")
	rejects(t, "unknown variant", attempt(l, "variant_id, def_snapshot, state", "'et-role/none', '{}'::jsonb, 'preparing'"), "exam_attempts_variant_id_fkey")

	// The clock: a pair, and by state.
	rejects(t, "started without deadline", attempt(l, "state, started_at, "+snapCols, "'running', now(), "+snap), "exam_attempts_clock_pair")
	rejects(t, "clock in preflight", attempt(l, "started_at, deadline", "now(), now()"), "exam_attempts_clock_state")
	rejects(t, "clock in preparing", attempt(l, "state, started_at, deadline, "+snapCols, "'preparing', now(), now(), "+snap), "exam_attempts_clock_state")
	rejects(t, "running without a clock", attempt(l, "state, "+snapCols, "'running', "+snap), "exam_attempts_clock_state")
	rejects(t, "paused without paused_at", attempt(l, "state, started_at, deadline, "+snapCols, "'paused', now(), now(), "+snap), "exam_attempts_paused_at")
	rejects(t, "paused_at while running", attempt(l, "state, started_at, deadline, paused_at, "+snapCols, "'running', now(), now(), now(), "+snap), "exam_attempts_paused_at")
	rejects(t, "submitted without submitted_at", attempt(l, "state, started_at, deadline, "+snapCols, "'submitted', now(), now(), "+snap), "exam_attempts_submitted_at")
	rejects(t, "submitted_at while running", attempt(l, "state, started_at, deadline, submitted_at, "+snapCols, "'running', now(), now(), now(), "+snap), "exam_attempts_submitted_at")
	rejects(t, "voided_at while preflight", attempt(l, "voided_at", "now()"), "exam_attempts_voided_at")
	rejects(t, "voided without voided_at", attempt(l, "state", "'voided'"), "exam_attempts_voided_at")
	rejects(t, "lost_at while running", attempt(l, "state, started_at, deadline, lost_at, "+snapCols, "'running', now(), now(), now(), "+snap), "exam_attempts_lost_at")
	rejects(t, "lost without lost_at", attempt(l, "state, started_at, deadline, access, "+snapCols, "'lost', now(), now(), 'closed', "+snap), "exam_attempts_lost_at")

	// R68: a lost attempt carries no result, retry date or provisional score and has closed access.
	lost := "state, started_at, deadline, lost_at, "
	lostVals := "'lost', now(), now(), now(), "
	rejects(t, "lost with a result", attempt(l, lost+"access, result, "+snapCols, lostVals+"'closed', 'not_yet', "+snap), "exam_attempts_lost_empty")
	rejects(t, "lost with a retry date", attempt(l, lost+"access, retry_after, "+snapCols, lostVals+"'closed', now(), "+snap), "exam_attempts_lost_empty")
	rejects(t, "lost with a provisional result", attempt(l, lost+"access, provisional_result, "+snapCols, lostVals+"'closed', '{}'::jsonb, "+snap), "exam_attempts_lost_empty")
	rejects(t, "lost with open access", attempt(l, lost+snapCols, lostVals+snap), "exam_attempts_lost_empty")

	// R67: variant and snapshot together, and from preparing on.
	rejects(t, "variant without snapshot", attempt(l, "variant_id", "'et-role/day-01'"), "exam_attempts_snapshot_pair")
	rejects(t, "snapshot without variant", attempt(l, "def_snapshot", "'{}'::jsonb"), "exam_attempts_snapshot_pair")
	rejects(t, "preparing without a variant", attempt(l, "state", "'preparing'"), "exam_attempts_snapshot_state")

	// Rows the CHECKs accept: a lost attempt, a voided one with neither variant nor clock, and one with both.
	asOwner(t, attempt(l, lost+"access, "+snapCols, lostVals+"'closed', "+snap))
	asOwner(t, attempt(l, "state, voided_at", "'voided', now()"))
	asOwner(t, attempt(l, "state, voided_at, started_at, deadline, "+snapCols, "'voided', now(), now(), now(), "+snap))
	// A lost attempt is not open, so the learner may start again at once (R50); a second open one is refused.
	asOwner(t, attempt(l, "", ""))
	rejects(t, "second open attempt", attempt(l, "", ""), "exam_attempts_one_open_idx")
	if got := asOwner(t, "SELECT count(*) FROM exam_attempts WHERE learner_id = '"+l+"'"); got != "4" {
		t.Fatalf("attempts: %q", got)
	}
}

func TestExamAttemptsCopyRubricsOnce(t *testing.T) {
	l := attemptFixture(t)
	id := strings.Fields(asOwner(t, attempt(l, "", "")+" RETURNING id"))[0]
	if got := asOwner(t, "SELECT count(*) FROM exam_attempt_rubrics"); got != "0" {
		t.Fatalf("rubrics before Start: %q", got)
	}
	// Another column does not copy.
	asOwner(t, "UPDATE exam_attempts SET paused_s = 1 WHERE id = '"+id+"'")
	if got := asOwner(t, "SELECT count(*) FROM exam_attempt_rubrics"); got != "0" {
		t.Fatalf("rubrics after an unrelated update: %q", got)
	}
	// Start, as dojo_api: the trigger writes a table dojo_api has no grant on.
	pw := envExample(t, "DOJO_API_DB_PASSWORD")
	if out, err := psqlAs(t, "dojo_api", pw, "UPDATE exam_attempts SET variant_id = 'et-role/day-01', def_snapshot = '{}'::jsonb, state = 'preparing', updated_at = now() WHERE id = '"+id+"'"); err != nil {
		t.Fatalf("start as dojo_api: %v %s", err, out)
	}
	if got := asOwner(t, "SELECT rubrics::text FROM exam_attempt_rubrics WHERE attempt_id = '"+id+"'"); got != `{"reply": ["r1", "r2"]}` {
		t.Fatalf("copied rubrics: %q", got)
	}
	// A later change of the variant's rubrics does not reach the copy, and a back-and-forth through
	// preflight (R50) copies nothing again.
	asOwner(t, "UPDATE exam_variants SET rubrics = '{\"x\":1}'::jsonb WHERE id = 'et-role/day-01'")
	asOwner(t, "UPDATE exam_attempts SET state = 'preflight' WHERE id = '"+id+"'")
	asOwner(t, "UPDATE exam_attempts SET state = 'preparing', variant_id = 'et-role/day-01' WHERE id = '"+id+"'")
	if got := asOwner(t, "SELECT count(*) || '/' || min(rubrics::text) FROM exam_attempt_rubrics"); got != `1/{"reply": ["r1", "r2"]}` {
		t.Fatalf("rubrics after a second Start: %q", got)
	}
	// The copy goes with the attempt.
	asOwner(t, "DELETE FROM exam_attempts WHERE id = '"+id+"'")
	if got := asOwner(t, "SELECT count(*) FROM exam_attempt_rubrics"); got != "0" {
		t.Fatalf("rubrics after delete: %q", got)
	}
}

// R57: answers are written only while the attempt is running and before its deadline.
func TestExamArtifactsGuard(t *testing.T) {
	l := attemptFixture(t)
	id := strings.Fields(asOwner(t, attempt(l, "state, started_at, deadline, "+snapCols,
		"'running', now(), now() + interval '1 hour', "+snap)+" RETURNING id"))[0]
	ins := func(body string) string {
		return "INSERT INTO exam_artifacts (org_id, attempt_id, item_code, body) SELECT org_id, id, 'reply', '" + body + "' FROM exam_attempts WHERE id = '" + id + "'"
	}
	asOwner(t, ins("a"))
	asOwner(t, "UPDATE exam_artifacts SET body = 'b', saved_at = now() WHERE attempt_id = '"+id+"'")
	rejects(t, "item twice", ins("c"), "exam_artifacts_attempt_item_key")
	rejects(t, "body over 20000", "INSERT INTO exam_artifacts (org_id, attempt_id, item_code, body) SELECT org_id, id, 'brief', repeat('x', 20001) FROM exam_attempts WHERE id = '"+id+"'", "exam_artifacts_body_check")

	asOwner(t, "UPDATE exam_attempts SET state = 'paused', paused_at = now() WHERE id = '"+id+"'")
	rejects(t, "update while paused", "UPDATE exam_artifacts SET body = 'p' WHERE attempt_id = '"+id+"'", "exam answers are closed")
	asOwner(t, "UPDATE exam_attempts SET state = 'running', paused_at = NULL WHERE id = '"+id+"'")
	asOwner(t, "UPDATE exam_artifacts SET body = 'r' WHERE attempt_id = '"+id+"'")

	asOwner(t, "UPDATE exam_attempts SET deadline = now() - interval '1 second' WHERE id = '"+id+"'")
	rejects(t, "update past the deadline", "UPDATE exam_artifacts SET body = 'late' WHERE attempt_id = '"+id+"'", "exam answers are closed")
	rejects(t, "insert past the deadline", strings.Replace(ins("c"), "'reply'", "'brief'", 1), "exam answers are closed")

	asOwner(t, "UPDATE exam_attempts SET state = 'submitted', submitted_at = now() WHERE id = '"+id+"'")
	rejects(t, "update after submit", "UPDATE exam_artifacts SET body = 's' WHERE attempt_id = '"+id+"'", "exam answers are closed")
	if got := asOwner(t, "SELECT body FROM exam_artifacts WHERE attempt_id = '"+id+"'"); got != "r" {
		t.Fatalf("answer kept: %q", got)
	}
}

func TestExamDefenseChecks(t *testing.T) {
	l := attemptFixture(t)
	id := strings.Fields(asOwner(t, attempt(l, "", "")+" RETURNING id"))[0]
	ins := func(pos, q string) string {
		return "INSERT INTO exam_defense (org_id, attempt_id, position, question) SELECT org_id, id, " + pos + ", " + q + " FROM exam_attempts WHERE id = '" + id + "'"
	}
	rejects(t, "position zero", ins("0", "'q'"), "exam_defense_position_check")
	rejects(t, "position four", ins("4", "'q'"), "exam_defense_position_check")
	rejects(t, "empty question", ins("1", "''"), "exam_defense_question_check")
	rejects(t, "question over 300", ins("1", "repeat('q', 301)"), "exam_defense_question_check")
	asOwner(t, ins("1", "'q'"))
	rejects(t, "position twice", ins("1", "'q'"), "exam_defense_attempt_position_key")
	rejects(t, "answer over 2000", "UPDATE exam_defense SET answer = repeat('a', 2001)", "exam_defense_answer_check")
	asOwner(t, "DELETE FROM exam_attempts WHERE id = '"+id+"'")
	if got := asOwner(t, "SELECT count(*) FROM exam_defense"); got != "0" {
		t.Fatalf("defense after attempt delete: %q", got)
	}
}

func TestMachinesAttemptID(t *testing.T) {
	l := attemptFixture(t)
	id := strings.Fields(asOwner(t, attempt(l, "", "")+" RETURNING id"))[0]
	m := func(cols, vals string) string { return machineSQL(l, cols, vals) }

	rejects(t, "lab with an attempt", m("kind, item_id, state, attempt_id", "'lab', 'a/b', 'queued', '"+id+"'"), "machines_lab_no_attempt")
	rejects(t, "exam with an item", m("kind, item_id, state", "'exam', 'a/b', 'queued'"), "machines_exam_shape")
	rejects(t, "exam preparing without an attempt", m("kind, state", "'exam', 'preparing'"), "machines_exam_shape")
	rejects(t, "exam ready without an attempt", m("kind, state", "'exam', 'ready'"), "machines_exam_shape")
	rejects(t, "exam running without an attempt", m("kind, state", "'exam', 'running'"), "machines_exam_shape")
	rejects(t, "pool exam with an attempt", "INSERT INTO machines (kind, state, attempt_id) VALUES ('exam', 'warm', '"+id+"')", "machines_exam_shape")
	rejects(t, "unknown attempt", m("kind, state, attempt_id", "'exam', 'preparing', gen_random_uuid()"), "machines_attempt_id_fkey")
	asOwner(t, "INSERT INTO machines (kind, state) VALUES ('exam', 'warm'), ('exam', 'creating')")
	asOwner(t, m("kind, state", "'exam', 'queued'"))
	asOwner(t, m("kind, state, attempt_id", "'exam', 'preparing', '"+id+"'"))

	// One machine per attempt while it is live; an ended one is history.
	rejects(t, "second live machine", m("kind, state, attempt_id", "'exam', 'running', '"+id+"'"), "machines_one_per_attempt_idx")
	asOwner(t, "UPDATE machines SET state = 'stopping', end_reason = 'submitted' WHERE attempt_id = '"+id+"'")
	rejects(t, "second live machine while stopping", m("kind, state, attempt_id", "'exam', 'ready', '"+id+"'"), "machines_one_per_attempt_idx")
	asOwner(t, "UPDATE machines SET state = 'destroyed', ended_at = now() WHERE attempt_id = '"+id+"'")
	asOwner(t, m("kind, state, attempt_id", "'exam', 'preparing', '"+id+"'"))
	asOwner(t, "UPDATE machines SET state = 'stopping', end_reason = 'voided' WHERE state = 'preparing'")
	asOwner(t, "UPDATE machines SET state = 'destroyed', ended_at = now() WHERE state = 'stopping'")

	// Deleting the attempt sets attempt_id null on the ended rows (they are kept, R20).
	asOwner(t, "DELETE FROM exam_attempts WHERE id = '"+id+"'")
	if got := asOwner(t, "SELECT count(*) FROM machines WHERE kind = 'exam' AND attempt_id IS NOT NULL"); got != "0" {
		t.Fatalf("machines still pointing at the deleted attempt: %q", got)
	}
	if got := asOwner(t, "SELECT count(*) FROM machines WHERE end_reason IN ('submitted', 'voided')"); got != "2" {
		t.Fatalf("ended exam machines: %q", got)
	}
}

// R55: an exam session may reach 36000 seconds, every other session stays at 14400, in the CHECK and in the
// close trigger.
func TestHostedSessionsExamCap(t *testing.T) {
	l := attemptFixture(t)
	ins := func(counted, secs string) string {
		return "INSERT INTO hosted_sessions (org_id, learner_id, started_at, ended_at, seconds, counted_as) SELECT org_id, id, now() - interval '11 hours', now() - interval '1 hour', " +
			secs + ", '" + counted + "' FROM learners WHERE id = '" + l + "'"
	}
	asOwner(t, ins("exam", "36000"))
	rejects(t, "exam over 36000", ins("exam", "36001"), "hosted_sessions_seconds_check")
	rejects(t, "allowance over 14400", ins("allowance", "14401"), "hosted_sessions_seconds_check")
	rejects(t, "pack over 14400", ins("pack", "36000"), "hosted_sessions_seconds_check")
	asOwner(t, "DELETE FROM hosted_sessions WHERE learner_id = '"+l+"'")

	// The close trigger clamps an exam session at 36000, not 14400, and ended_at stays the real end.
	a := strings.Fields(asOwner(t, attempt(l, "state, started_at, deadline, "+snapCols, "'running', now(), now(), "+snap)+" RETURNING id"))[0]
	m := strings.Fields(asOwner(t, machineSQL(l, "kind, state, attempt_id", "'exam', 'running', '"+a+"'")+" RETURNING id"))[0]
	asOwner(t, "INSERT INTO hosted_sessions (org_id, learner_id, machine_id, started_at, counted_as) SELECT org_id, id, '"+m+"', now() - interval '11 hours', 'exam' FROM learners WHERE id = '"+l+"'")
	asOwner(t, "UPDATE machines SET state = 'stopping', end_reason = 'expired' WHERE id = '"+m+"'")
	if got := asOwner(t, "SELECT seconds || '/' || (ended_at - started_at > interval '10 hours 59 minutes') FROM hosted_sessions WHERE machine_id = '"+m+"'"); got != "36000/true" {
		t.Fatalf("long exam session: %q", got)
	}
}

// R57 under concurrency: a pause that has not committed blocks an autosave, and the autosave is refused once
// it commits. The write runs as dojo_api, so FOR SHARE in the guard is covered by its grants.
func TestExamArtifactsGuardWaitsForPause(t *testing.T) {
	l := attemptFixture(t)
	id := strings.Fields(asOwner(t, attempt(l, "state, started_at, deadline, "+snapCols,
		"'running', now(), now() + interval '1 hour', "+snap)+" RETURNING id"))[0]
	asOwner(t, "INSERT INTO exam_artifacts (org_id, attempt_id, item_code, body) SELECT org_id, id, 'reply', 'a' FROM exam_attempts WHERE id = '"+id+"'")

	done := make(chan error, 1)
	go func() {
		_, err := psqlAs(t, "dojo", envExample(t, "POSTGRES_PASSWORD"),
			"BEGIN; UPDATE exam_attempts SET state = 'paused', paused_at = now() WHERE id = '"+id+"'; SELECT pg_sleep(3); COMMIT")
		done <- err
	}()
	time.Sleep(1 * time.Second)
	start := time.Now()
	out, err := psqlAs(t, "dojo_api", envExample(t, "DOJO_API_DB_PASSWORD"),
		"UPDATE exam_artifacts SET body = 'late', saved_at = now() WHERE attempt_id = '"+id+"'")
	waited := time.Since(start)
	if perr := <-done; perr != nil {
		t.Fatalf("pause: %v", perr)
	}
	if err == nil || !strings.Contains(out, "exam answers are closed") {
		t.Fatalf("autosave over a pending pause: %v %q", err, out)
	}
	if waited < 1500*time.Millisecond {
		t.Fatalf("autosave did not wait for the pause: %v", waited)
	}
	if got := asOwner(t, "SELECT body FROM exam_artifacts WHERE attempt_id = '"+id+"'"); got != "a" {
		t.Fatalf("answer: %q", got)
	}
}
