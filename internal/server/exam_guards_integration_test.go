//go:build integration

package server_test

import (
	"strings"
	"testing"
	"time"
)

// Migration 00039 (design 3.13): the attempt guard trigger, the answer and item guards, publish_attempt,
// void_attempt and exam_rubrics. Fixtures come from attemptFixture (exam_attempts_integration_test.go).

const (
	egEmail = "guards-it@example.test"
	egPrep  = "state, " + snapCols
	egRun   = "state, started_at, deadline, " + snapCols
	egPause = "state, started_at, deadline, paused_at, " + snapCols
	egSub   = "state, started_at, deadline, submitted_at, " + snapCols
	egPub   = "state, started_at, deadline, submitted_at, defend_closed_at, result, items_passed, published_at, grade_status, " + snapCols
	egLost  = "state, started_at, deadline, lost_at, access, " + snapCols
)

var (
	egPrepV  = "'preparing', " + snap
	egRunV   = "'running', now(), now() + interval '1 hour', " + snap
	egPauseV = "'paused', now(), now() + interval '1 hour', now(), " + snap
	egSubV   = "'submitted', now(), now() + interval '1 hour', now(), " + snap
	egPubV   = "'published', now(), now() + interval '1 hour', now(), now(), 'not_yet', 1, now(), 'published', " + snap
	egLostV  = "'lost', now(), now() + interval '1 hour', now(), 'closed', " + snap
)

func egAPI(t *testing.T, sql string) (string, error) {
	t.Helper()
	return psqlAs(t, "dojo_api", envExample(t, "DOJO_API_DB_PASSWORD"), sql)
}

func egAdmin(t *testing.T, sql string) (string, error) {
	t.Helper()
	return psqlAs(t, "dojo_admin", envExample(t, "DOJO_ADMIN_DB_PASSWORD"), sql)
}

func egOwner(t *testing.T, sql string) (string, error) {
	t.Helper()
	return psqlAs(t, "dojo", envExample(t, "POSTGRES_PASSWORD"), sql)
}

// egExpect checks a statement result: want "" means success, else the error must contain want.
func egExpect(t *testing.T, out string, err error, want string) {
	t.Helper()
	switch {
	case want == "" && err != nil:
		t.Fatalf("want success, got %v %q", err, out)
	case want != "" && err == nil:
		t.Fatalf("want %q, the statement succeeded: %q", want, out)
	case want != "" && !strings.Contains(out, want):
		t.Fatalf("want %q, got %q", want, out)
	}
}

// guardsFixture is attemptFixture plus what the guard tests share: an address for the learner, a second variant
// of the role, a variant of another role, and cleanup that removes passes and mail before the attempts.
func guardsFixture(t *testing.T) string {
	t.Helper()
	l := attemptFixture(t)
	asOwner(t, "UPDATE learners SET email = '"+egEmail+"' WHERE id = '"+l+"'")
	asOwner(t, "INSERT INTO roles (org_id, slug, title, summary, kind, has_exam) SELECT id, 'et-other', 'O', 's', 'role', true FROM orgs WHERE slug = 'public'")
	for _, v := range []string{"et-role/day-02", "et-other/day-01"} {
		asOwner(t, "INSERT INTO exam_variants (id, org_id, role_id, catalog_version, parts, rubrics, defend, bundle_key, bundle_sha256, bundle_bytes) "+
			"SELECT '"+v+"', o.id, r.id, '"+ctVersion+"', '{}'::jsonb, '"+attemptRubrics+"'::jsonb, '[\"a\",\"b\",\"c\"]'::jsonb, "+
			"'exams/"+v+"/"+examSHA+".tar.gz', '"+examSHA+"', 1 FROM orgs o, roles r WHERE o.slug = 'public' AND r.slug = split_part('"+v+"', '/', 1)")
	}
	reset := func() {
		asOwner(t, "DELETE FROM role_passes WHERE role_id IN (SELECT id FROM roles WHERE slug LIKE 'et-%')")
		asOwner(t, "DELETE FROM email_outbox WHERE to_address = '"+egEmail+"'")
		asOwner(t, "INSERT INTO system_flags (key, value) VALUES ('pass_review_required', 'true'::jsonb) ON CONFLICT (key) DO UPDATE SET value = 'true'::jsonb")
		asOwner(t, "DELETE FROM notification_prefs WHERE learner_id = '"+l+"'")
	}
	// The compose API sends E2 and E3 and mark_email_sent clears to_address, which these reads key on.
	asOwner(t, `CREATE OR REPLACE FUNCTION it_guards_quiet_outbox() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF current_setting('application_name') = 'dojo-api' AND OLD.to_address = '`+egEmail+`' THEN
    RAISE EXCEPTION 'it_guards_quiet_outbox: the outbox is quiet in this test';
  END IF;
  RETURN NEW;
END $$`)
	asOwner(t, "DROP TRIGGER IF EXISTS it_guards_quiet_outbox ON email_outbox")
	asOwner(t, "CREATE TRIGGER it_guards_quiet_outbox BEFORE UPDATE ON email_outbox FOR EACH ROW EXECUTE FUNCTION it_guards_quiet_outbox()")
	reset()
	t.Cleanup(func() {
		reset()
		asOwner(t, "DROP TRIGGER IF EXISTS it_guards_quiet_outbox ON email_outbox")
	})
	return l
}

// egReset removes the learner's attempts (and what hangs on them) between cases.
func egReset(t *testing.T, l string) {
	t.Helper()
	asOwner(t, "DELETE FROM role_passes WHERE learner_id = '"+l+"'")
	asOwner(t, "DELETE FROM machines WHERE learner_id = '"+l+"'")
	asOwner(t, "DELETE FROM exam_attempts WHERE learner_id = '"+l+"'")
	asOwner(t, "DELETE FROM inbox_items WHERE learner_id = '"+l+"'")
	asOwner(t, "DELETE FROM email_outbox WHERE to_address = '"+egEmail+"'")
}

func egAttempt(t *testing.T, l, cols, vals string) string {
	t.Helper()
	return strings.Fields(asOwner(t, attempt(l, cols, vals)+" RETURNING id"))[0]
}

// egMachine inserts an exam machine row of the attempt; reason "" is null and age is a Postgres interval.
func egMachine(t *testing.T, l, id, state, reason, age string) {
	t.Helper()
	r, ended := "NULL", "NULL"
	if reason != "" {
		r = "'" + reason + "'"
	}
	if state == "destroyed" || state == "failed" {
		ended = "now()"
	}
	asOwner(t, machineSQL(l, "kind, state, attempt_id, end_reason, ended_at, created_at",
		"'exam', '"+state+"', '"+id+"', "+r+", "+ended+", now() - interval '"+age+"'"))
}

func egState(t *testing.T, id string) string {
	t.Helper()
	return asOwner(t, "SELECT state FROM exam_attempts WHERE id = '"+id+"'")
}

// R50, R67, R68 and 3.7: every move dojo_api may make, and a sample of those it may not.
func TestExamAttemptGuardMoves(t *testing.T) {
	l := guardsFixture(t)
	const snapJSON = `'{"items":[]}'::jsonb`
	set := func(s string) string {
		return "UPDATE exam_attempts SET " + s + ", updated_at = now() WHERE id = '$ID'"
	}
	cases := []struct{ name, cols, vals, sql, want string }{
		{"preflight to preparing", "", "", set("state = 'preparing', variant_id = 'et-role/day-01', def_snapshot = " + snapJSON), ""},
		{"preflight to running", "", "", set("state = 'running', started_at = now(), deadline = now() + interval '1 hour'"), "cannot move from preflight to running"},
		{"preflight to submitted", "", "", set("state = 'submitted', submitted_at = now()"), "cannot move from preflight to submitted"},
		{"variant without the move", "", "", set("variant_id = 'et-role/day-01', def_snapshot = " + snapJSON), "set when the attempt moves to preparing"},
		{"variant of another role", "", "", set("state = 'preparing', variant_id = 'et-other/day-01', def_snapshot = " + snapJSON), "does not belong to the role"},
		{"preparing to preflight", egPrep, egPrepV, set("state = 'preflight'"), ""},
		{"preparing to running", egPrep, egPrepV, set("state = 'running', started_at = now(), deadline = now() + interval '3 hours'"), ""},
		{"preparing to submitted", egPrep, egPrepV, set("state = 'submitted', submitted_at = now()"), "cannot move from preparing to submitted"},
		{"running to paused", egRun, egRunV, set("state = 'paused', paused_at = now()"), ""},
		{"running to submitted", egRun, egRunV, set("state = 'submitted', submitted_at = now(), submit_reason = 'learner'"), ""},
		{"running to preflight", egRun, egRunV, set("state = 'preflight'"), "cannot move from running to preflight"},
		{"running to published", egRun, egRunV, set("state = 'published'"), "cannot move from running to published"},
		{"running to voided", egRun, egRunV, set("state = 'voided'"), "cannot move from running to voided"},
		{"paused to running", egPause, egPauseV, set("state = 'running', paused_at = NULL"), ""},
		{"paused to submitted", egPause, egPauseV, set("state = 'submitted', paused_at = NULL, submitted_at = now()"), ""},
		{"paused to preparing", egPause, egPauseV, set("state = 'preparing', paused_at = NULL"), "cannot move from paused to preparing"},
		{"submitted to grade_pending", egSub, egSubV, set("state = 'grade_pending'"), ""},
		{"submitted to published", egSub, egSubV, set("state = 'published'"), "cannot move from submitted to published"},
		{"submitted to running", egSub, egSubV, set("state = 'running', submitted_at = NULL"), "cannot move from submitted to running"},
		{"grade_pending to published", "state, started_at, deadline, submitted_at, " + snapCols, "'grade_pending', now(), now() + interval '1 hour', now(), " + snap, set("state = 'published'"), "cannot move from grade_pending to published"},
		{"grade_pending to submitted", "state, started_at, deadline, submitted_at, " + snapCols, "'grade_pending', now(), now() + interval '1 hour', now(), " + snap, set("state = 'submitted'"), "cannot move from grade_pending to submitted"},
		{"published to appealed", egPub, egPubV, set("state = 'appealed'"), "cannot move from published to appealed"},
		{"published to running", egPub, egPubV, set("state = 'running'"), "a published attempt cannot move to running"},
		{"lost to running", egLost, egLostV, set("state = 'running', lost_at = NULL, access = 'open'"), "an attempt in lost cannot move"},
		{"voided to preflight", "state, voided_at", "'voided', now()", set("state = 'preflight'"), "an attempt in voided cannot move"},
		{"variant changes", egPrep, egPrepV, set("variant_id = 'et-role/day-02'"), "do not change"},
		{"snapshot changes", egPrep, egPrepV, set("def_snapshot = " + snapJSON), "do not change"},
		{"variant cleared", egPrep, egPrepV, set("variant_id = NULL, def_snapshot = NULL"), "do not change"},
		{"same variant and snapshot", egPrep, egPrepV, set("variant_id = variant_id, def_snapshot = def_snapshot, access = 'closed'"), ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			egReset(t, l)
			id := egAttempt(t, l, c.cols, c.vals)
			out, err := egAPI(t, strings.ReplaceAll(c.sql, "$ID", id))
			egExpect(t, out, err, c.want)
		})
	}

	// R50 then R67: a preparing attempt sent back to preflight keeps its variant and snapshot for the next Start.
	egReset(t, l)
	id := egAttempt(t, l, "", "")
	for _, sql := range []string{"state = 'preparing', variant_id = 'et-role/day-01', def_snapshot = '{}'::jsonb", "state = 'preflight'", "state = 'preparing'"} {
		if out, err := egAPI(t, "UPDATE exam_attempts SET "+sql+" WHERE id = '"+id+"'"); err != nil {
			t.Fatalf("%s: %v %s", sql, err, out)
		}
	}
	if got := asOwner(t, "SELECT count(*) FROM exam_attempt_rubrics WHERE attempt_id = '"+id+"'"); got != "1" {
		t.Fatalf("rubric copies after a second Start: %q", got)
	}
}

// Terminal states hold for the migration role too; the publication moves it makes are the ones the functions make.
func TestExamAttemptGuardOwner(t *testing.T) {
	l := guardsFixture(t)
	set := func(s string) string { return "UPDATE exam_attempts SET " + s + " WHERE id = '$ID'" }
	cases := []struct{ name, cols, vals, sql, want string }{
		{"lost to running", egLost, egLostV, set("state = 'running', lost_at = NULL, access = 'open'"), "an attempt in lost cannot move"},
		{"lost to voided", egLost, egLostV, set("state = 'voided', voided_at = now(), lost_at = NULL, access = 'closed'"), "an attempt in lost cannot move"},
		{"voided to running", "state, voided_at, " + snapCols, "'voided', now(), " + snap, set("state = 'running', voided_at = NULL"), "an attempt in voided cannot move"},
		{"published to running", egPub, egPubV, set("state = 'running'"), "a published attempt cannot move to running"},
		{"published to appealed", egPub, egPubV, set("state = 'appealed'"), ""},
		{"published to voided", egPub, egPubV, set("state = 'voided', voided_at = now()"), ""},
		{"result changes while published", egPub, egPubV, set("result = 'passed'"), "the result of a published attempt does not change"},
		{"result changes while appealed", egPub, strings.Replace(egPubV, "'published'", "'appealed'", 1), set("result = 'passed'"), ""},
		{"submitted to published", egSub, egSubV, set("state = 'published', result = 'not_yet', items_passed = 1, published_at = now(), grade_status = 'published'"), ""},
		{"variant changes", egPrep, egPrepV, set("variant_id = 'et-role/day-02'"), "do not change"},
		{"snapshot changes", egPrep, egPrepV, set("def_snapshot = '{}'::jsonb"), "do not change"},
		{"variant of another role", "", "", set("state = 'preparing', variant_id = 'et-other/day-01', def_snapshot = '{}'::jsonb"), "does not belong to the role"},
		{"lost with a live machine", egRun, egRunV, set("state = 'lost', lost_at = now(), access = 'closed'"), ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			egReset(t, l)
			id := egAttempt(t, l, c.cols, c.vals)
			out, err := egOwner(t, strings.ReplaceAll(c.sql, "$ID", id))
			egExpect(t, out, err, c.want)
		})
	}
	t.Run("delete in any state", func(t *testing.T) {
		for _, st := range []struct{ cols, vals string }{{egRun, egRunV}, {egPub, egPubV}, {egLost, egLostV}} {
			egReset(t, l)
			id := egAttempt(t, l, st.cols, st.vals)
			if out, err := egOwner(t, "DELETE FROM exam_attempts WHERE id = '"+id+"'"); err != nil {
				t.Fatalf("owner delete: %v %s", err, out)
			}
		}
	})
}

// The guard repeats the grants: a role that holds every column privilege still cannot publish, void or insert a
// finished attempt. Runs as a throwaway role with ALL on the table, so the trigger is the only thing that refuses.
func TestExamAttemptGuardWithoutGrants(t *testing.T) {
	l := guardsFixture(t)
	_, _ = egOwner(t, "DROP OWNED BY it_attempt_writer")
	if out, err := egOwner(t, "DROP ROLE IF EXISTS it_attempt_writer"); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	asOwner(t, "CREATE ROLE it_attempt_writer")
	asOwner(t, "GRANT ALL ON exam_attempts TO it_attempt_writer")
	asOwner(t, "GRANT SELECT (id, role_id) ON exam_variants TO it_attempt_writer")
	asOwner(t, "GRANT SELECT ON machines, learners, roles TO it_attempt_writer")
	t.Cleanup(func() {
		asOwner(t, "DROP OWNED BY it_attempt_writer")
		asOwner(t, "DROP ROLE it_attempt_writer")
	})
	as := func(sql string) (string, error) { return egOwner(t, "SET ROLE it_attempt_writer; "+sql) }

	egReset(t, l)
	id := egAttempt(t, l, egSub, egSubV)
	for name, sql := range map[string]string{
		"result":       "UPDATE exam_attempts SET result = 'passed' WHERE id = '" + id + "'",
		"grade_status": "UPDATE exam_attempts SET grade_status = 'published' WHERE id = '" + id + "'",
		"items_passed": "UPDATE exam_attempts SET items_passed = 5 WHERE id = '" + id + "'",
		"published_at": "UPDATE exam_attempts SET published_at = now() WHERE id = '" + id + "'",
		"retry_after":  "UPDATE exam_attempts SET retry_after = now() WHERE id = '" + id + "'",
		"voided_at":    "UPDATE exam_attempts SET voided_at = now() WHERE id = '" + id + "'",
	} {
		t.Run("write "+name, func(t *testing.T) {
			out, err := as(sql)
			egExpect(t, out, err, "only the publication functions")
		})
	}
	t.Run("move to published", func(t *testing.T) {
		out, err := as("UPDATE exam_attempts SET state = 'published' WHERE id = '" + id + "'")
		egExpect(t, out, err, "cannot move from submitted to published")
	})
	t.Run("move to voided", func(t *testing.T) {
		out, err := as("UPDATE exam_attempts SET state = 'voided' WHERE id = '" + id + "'")
		egExpect(t, out, err, "cannot move from submitted to voided")
	})
	t.Run("delete a submitted attempt", func(t *testing.T) {
		out, err := as("DELETE FROM exam_attempts WHERE id = '" + id + "'")
		egExpect(t, out, err, "only a preflight attempt can be deleted")
	})
	t.Run("insert a finished attempt", func(t *testing.T) {
		egReset(t, l)
		out, err := as(attempt(l, "state, started_at, deadline, "+snapCols, "'running', now(), now(), "+snap))
		egExpect(t, out, err, "a new attempt starts in preflight and unpublished")
		out, err = as(attempt(l, "result", "'passed'"))
		egExpect(t, out, err, "a new attempt starts in preflight and unpublished")
		out, err = as(attempt(l, "", ""))
		egExpect(t, out, err, "")
	})
}

// R68: dojo_api may move a running or paused attempt to lost only when its newest machine row ended lost or expired.
func TestExamAttemptGuardLost(t *testing.T) {
	l := guardsFixture(t)
	const toLost = "UPDATE exam_attempts SET state = 'lost', lost_at = now(), access = 'closed', paused_at = NULL WHERE id = '$ID'"
	cases := []struct {
		name, cols, vals string
		machines         [][3]string // state, end_reason, age
		want             string
	}{
		{"no machine", egRun, egRunV, nil, "the machine of the attempt is not lost"},
		{"live machine", egRun, egRunV, [][3]string{{"running", "", "0 seconds"}}, "the machine of the attempt is not lost"},
		{"stopping for submit", egRun, egRunV, [][3]string{{"stopping", "submitted", "0 seconds"}}, "the machine of the attempt is not lost"},
		{"stopping canceled", egRun, egRunV, [][3]string{{"stopping", "canceled", "0 seconds"}}, "the machine of the attempt is not lost"},
		{"destroyed stopped", egRun, egRunV, [][3]string{{"destroyed", "stopped", "0 seconds"}}, "the machine of the attempt is not lost"},
		{"destroyed suspended", egRun, egRunV, [][3]string{{"destroyed", "suspended", "0 seconds"}}, "the machine of the attempt is not lost"},
		{"stopping lost", egRun, egRunV, [][3]string{{"stopping", "lost", "0 seconds"}}, ""},
		{"failed lost", egRun, egRunV, [][3]string{{"failed", "lost", "0 seconds"}}, ""},
		{"destroyed expired", egRun, egRunV, [][3]string{{"destroyed", "expired", "0 seconds"}}, ""},
		{"stopping expired", egRun, egRunV, [][3]string{{"stopping", "expired", "0 seconds"}}, ""},
		{"paused attempt, lost machine", egPause, egPauseV, [][3]string{{"failed", "lost", "0 seconds"}}, ""},
		{"paused attempt, live machine", egPause, egPauseV, [][3]string{{"running", "", "0 seconds"}}, "the machine of the attempt is not lost"},
		{"older lost, newest live", egRun, egRunV, [][3]string{{"failed", "lost", "1 hour"}, {"running", "", "0 seconds"}}, "the machine of the attempt is not lost"},
		{"older live-looking, newest lost", egRun, egRunV, [][3]string{{"destroyed", "stopped", "1 hour"}, {"failed", "lost", "0 seconds"}}, ""},
		{"running past the deadline", egRun, "'running', now() - interval '2 hours', now() - interval '1 second', " + snap,
			[][3]string{{"failed", "lost", "0 seconds"}}, "submitted, not lost"},
		{"preparing", egPrep, egPrepV, [][3]string{{"failed", "lost", "0 seconds"}}, "cannot move from preparing to lost"},
		{"submitted, lost machine", egSub, egSubV, [][3]string{{"failed", "lost", "0 seconds"}}, ""},
		{"grade_pending", "state, started_at, deadline, submitted_at, defend_closed_at, "+snapCols,
			"'grade_pending', now(), now() + interval '1 hour', now(), now(), " + snap, [][3]string{{"failed", "lost", "0 seconds"}}, "cannot move from grade_pending to lost"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			egReset(t, l)
			id := egAttempt(t, l, c.cols, c.vals)
			for _, m := range c.machines {
				egMachine(t, l, id, m[0], m[1], m[2])
			}
			out, err := egAPI(t, strings.ReplaceAll(toLost, "$ID", id))
			egExpect(t, out, err, c.want)
			if c.want == "" {
				if got := asOwner(t, "SELECT state||'/'||access||'/'||(result IS NULL)||'/'||(retry_after IS NULL)||'/'||(paused_at IS NULL) FROM exam_attempts WHERE id = '"+id+"'"); got != "lost/closed/true/true/true" {
					t.Fatalf("lost row: %q", got)
				}
				// Terminal for dojo_api as well.
				out, err = egAPI(t, "UPDATE exam_attempts SET state = 'running', lost_at = NULL, access = 'open' WHERE id = '"+id+"'")
				egExpect(t, out, err, "an attempt in lost cannot move")
			}
		})
	}
}

func TestExamAttemptGuardDelete(t *testing.T) {
	l := guardsFixture(t)
	for _, c := range []struct{ name, cols, vals, want string }{
		{"preflight", "", "", ""},
		{"preparing", egPrep, egPrepV, "only a preflight attempt can be deleted"},
		{"running", egRun, egRunV, "only a preflight attempt can be deleted"},
		{"submitted", egSub, egSubV, "only a preflight attempt can be deleted"},
		{"published", egPub, egPubV, "only a preflight attempt can be deleted"},
		{"lost", egLost, egLostV, "only a preflight attempt can be deleted"},
	} {
		t.Run(c.name, func(t *testing.T) {
			egReset(t, l)
			id := egAttempt(t, l, c.cols, c.vals)
			out, err := egAPI(t, "DELETE FROM exam_attempts WHERE id = '"+id+"'")
			egExpect(t, out, err, c.want)
		})
	}

	// The cascade of delete_learner runs as the table's owner, so it passes the guard whatever the state (R66).
	egReset(t, l)
	id := egAttempt(t, l, egRun, egRunV)
	if out, err := egAPI(t, "SELECT delete_learner('"+l+"')"); err != nil || out != "t" {
		t.Fatalf("delete_learner with a running attempt: %v %q", err, out)
	}
	if got := asOwner(t, "SELECT count(*) FROM exam_attempts WHERE id = '"+id+"'"); got != "0" {
		t.Fatalf("attempt after the learner's delete: %q", got)
	}
}

// R57 and R67: a reply is for a rubric item of the attempt's snapshot.
func TestExamArtifactsItemMustBeRubric(t *testing.T) {
	l := guardsFixture(t)
	egReset(t, l)
	id := egAttempt(t, l, egRun, egRunV)
	ins := func(code string) string {
		return "INSERT INTO exam_artifacts (org_id, attempt_id, item_code, body) SELECT org_id, id, '" + code + "', 'x' FROM exam_attempts WHERE id = '" + id + "'"
	}
	out, err := egAPI(t, ins("reply"))
	egExpect(t, out, err, "")
	out, err = egAPI(t, ins("fixes"))
	egExpect(t, out, err, "not a rubric item of the attempt")
	out, err = egAPI(t, ins("nope"))
	egExpect(t, out, err, "not a rubric item of the attempt")

	// A snapshot with no item list admits nothing.
	egReset(t, l)
	id = egAttempt(t, l, egRun, "'running', now(), now() + interval '1 hour', 'et-role/day-01', '{}'::jsonb")
	out, err = egAPI(t, ins("reply"))
	egExpect(t, out, err, "not a rubric item of the attempt")

	// Closed answers keep their own message.
	egReset(t, l)
	id = egAttempt(t, l, egPause, egPauseV)
	out, err = egAPI(t, ins("reply"))
	egExpect(t, out, err, "exam answers are closed")
}

// Item rows are written while the attempt is submitted, for an item of its snapshot, and not after publication.
func TestExamItemResultsGuard(t *testing.T) {
	l := guardsFixture(t)
	ins := func(id, code string) string {
		return "INSERT INTO exam_item_results (org_id, attempt_id, item_code, passed, learner_summary) SELECT org_id, id, '" + code + "', true, 'Met the bar.' FROM exam_attempts WHERE id = '" + id + "'"
	}
	egReset(t, l)
	id := egAttempt(t, l, egSub, egSubV)
	out, err := egAPI(t, ins(id, "reply"))
	egExpect(t, out, err, "")
	out, err = egAPI(t, ins(id, "reply"))
	egExpect(t, out, err, "exam_item_results_attempt_item_key")
	out, err = egAPI(t, ins(id, "nope"))
	egExpect(t, out, err, "not an item of the attempt")
	out, err = egAPI(t, "UPDATE exam_item_results SET passed = false, updated_at = now() WHERE attempt_id = '"+id+"'")
	egExpect(t, out, err, "")

	for _, c := range []struct{ name, cols, vals string }{
		{"running", egRun, egRunV}, {"preparing", egPrep, egPrepV}, {"published", egPub, egPubV},
	} {
		egReset(t, l)
		other := egAttempt(t, l, c.cols, c.vals)
		out, err = egAPI(t, ins(other, "reply"))
		egExpect(t, out, err, "the attempt is not waiting for its results")
	}

	// Pieces of the row that CHECKs own.
	egReset(t, l)
	id = egAttempt(t, l, egSub, egSubV)
	rejects(t, "empty summary", "INSERT INTO exam_item_results (org_id, attempt_id, item_code, passed, learner_summary) SELECT org_id, id, 'reply', true, '' FROM exam_attempts WHERE id = '"+id+"'", "exam_item_results_learner_summary_check")
	rejects(t, "override without who", "INSERT INTO exam_item_results (org_id, attempt_id, item_code, passed, learner_summary, override_passed) SELECT org_id, id, 'reply', true, 's', true FROM exam_attempts WHERE id = '"+id+"'", "exam_item_results_override_pair")
	rejects(t, "note without override", "INSERT INTO exam_item_results (org_id, attempt_id, item_code, passed, learner_summary, override_note) SELECT org_id, id, 'reply', true, 's', 'n' FROM exam_attempts WHERE id = '"+id+"'", "exam_item_results_override_note")
	rejects(t, "rubric_result not an object", "INSERT INTO exam_item_results (org_id, attempt_id, item_code, passed, learner_summary, rubric_result) SELECT org_id, id, 'reply', true, 's', '[]'::jsonb FROM exam_attempts WHERE id = '"+id+"'", "exam_item_results_rubric_result_check")
}

// egScored makes a submitted attempt with defend closed and one result row per item (fixes, reply, brief) with the
// given passes.
func egScored(t *testing.T, l string, fixes, reply, brief bool) string {
	t.Helper()
	egReset(t, l)
	id := egAttempt(t, l, egSub+", defend_closed_at", egSubV+", now()")
	for code, p := range map[string]bool{"fixes": fixes, "reply": reply, "brief": brief} {
		v := "false"
		if p {
			v = "true"
		}
		asOwner(t, "INSERT INTO exam_item_results (org_id, attempt_id, item_code, passed, learner_summary) SELECT org_id, id, '"+code+"', "+v+", 'S' FROM exam_attempts WHERE id = '"+id+"'")
	}
	return id
}

func egPublish(t *testing.T, id string) (string, error) {
	t.Helper()
	return egAPI(t, "SELECT publish_attempt('"+id+"')")
}

func TestPublishAttemptRefusals(t *testing.T) {
	l := guardsFixture(t)
	out, err := egPublish(t, "00000000-0000-0000-0000-000000000000")
	egExpect(t, out, err, "no such attempt")

	egReset(t, l)
	id := egAttempt(t, l, egRun, egRunV)
	out, err = egPublish(t, id)
	egExpect(t, out, err, "the attempt is not submitted")

	egReset(t, l)
	id = egAttempt(t, l, egSub, egSubV)
	out, err = egPublish(t, id)
	egExpect(t, out, err, "defend is not closed")

	// Two of three items scored: one row missing.
	id = egScored(t, l, true, true, true)
	asOwner(t, "DELETE FROM exam_item_results WHERE attempt_id = '"+id+"' AND item_code = 'brief'")
	out, err = egPublish(t, id)
	egExpect(t, out, err, "does not have a result for every item")

	// An item row outside the snapshot does not stand in for a missing one.
	asOwner(t, "INSERT INTO exam_item_results (org_id, attempt_id, item_code, passed, learner_summary) SELECT org_id, id, 'extra', true, 'S' FROM exam_attempts WHERE id = '"+id+"'")
	out, err = egPublish(t, id)
	egExpect(t, out, err, "does not have a result for every item")

	// pass_items must be an integer from 1 to the number of items: a raw cast error never reaches the caller.
	for _, v := range []string{`"3"`, `2.5`, `0`, `4`, `99999999999`, `-1`, `null`} {
		egReset(t, l)
		id = egAttempt(t, l, egSub+", defend_closed_at", "'submitted', now(), now() + interval '1 hour', now(), 'et-role/day-01', '{\"items\":[{\"code\":\"fixes\"},{\"code\":\"reply\"},{\"code\":\"brief\"}],\"pass_items\":"+v+"}'::jsonb, now()")
		for _, c := range []string{"fixes", "reply", "brief"} {
			asOwner(t, "INSERT INTO exam_item_results (org_id, attempt_id, item_code, passed, learner_summary) SELECT org_id, id, '"+c+"', true, 'S' FROM exam_attempts WHERE id = '"+id+"'")
		}
		out, err = egPublish(t, id)
		if err == nil || !strings.Contains(out, "pass_items") && !strings.Contains(out, "no usable snapshot") || strings.Contains(out, "invalid input") || strings.Contains(out, "out of range for type") {
			t.Fatalf("pass_items %s: %v %q", v, err, out)
		}
	}

	// A snapshot with no items or no pass_items cannot be published.
	egReset(t, l)
	id = egAttempt(t, l, egSub+", defend_closed_at", "'submitted', now(), now() + interval '1 hour', now(), 'et-role/day-01', '{}'::jsonb, now()")
	out, err = egPublish(t, id)
	egExpect(t, out, err, "no usable snapshot")

	if out, err = egAdmin(t, "SELECT publish_attempt('"+id+"')"); err == nil || !strings.Contains(out, "permission denied") {
		t.Fatalf("dojo_admin publish: %v %q", err, out)
	}
	if got := asOwner(t, "SELECT count(*) FROM email_outbox WHERE to_address = '"+egEmail+"'"); got != "0" {
		t.Fatalf("mail after refusals: %q", got)
	}
}

// A void deletes the attempt's unsent E2 and E3 rows, so the sender does not retry a voided attempt; sent rows and
// the rows of other attempts stay (issue 373).
func TestVoidDropsTheUnsentResultMail(t *testing.T) {
	l := guardsFixture(t)
	id := egScored(t, l, true, false, false)
	if out, err := egPublish(t, id); err != nil || out != "published" {
		t.Fatalf("publish: %v %q", err, out)
	}
	asOwner(t, "INSERT INTO email_outbox (learner_id, to_address, kind, ref, sent_at) VALUES ('"+l+"', NULL, 'E2', '"+id+"', now())")
	asOwner(t, "INSERT INTO email_outbox (learner_id, to_address, kind, ref) VALUES ('"+l+"', '"+egEmail+"', 'E2', 'other-attempt')")
	t.Cleanup(func() { asOwner(t, "DELETE FROM email_outbox WHERE ref = 'other-attempt' OR ref = '"+id+"'") })
	if got := asOwner(t, "SELECT count(*) FROM email_outbox WHERE ref = '"+id+"' AND sent_at IS NULL"); got != "1" {
		t.Fatalf("unsent rows before the void: %q", got)
	}
	if out, err := egAdmin(t, "SELECT void_attempt('"+id+"', 'r', 'published')"); err != nil || out != "t" {
		t.Fatalf("void: %v %q", err, out)
	}
	if got := asOwner(t, "SELECT string_agg(kind||'/'||(sent_at IS NOT NULL)::text, ',' ORDER BY kind) FROM email_outbox WHERE ref = '"+id+"'"); got != "E2/true" {
		t.Fatalf("rows of the voided attempt: %q, want only the sent E2", got)
	}
	if got := asOwner(t, "SELECT count(*) FROM email_outbox WHERE ref = 'other-attempt' AND sent_at IS NULL"); got != "1" {
		t.Fatalf("another attempt's row: %q", got)
	}
}

func TestPublishAttemptNotYet(t *testing.T) {
	l := guardsFixture(t)
	id := egScored(t, l, true, false, false)
	out, err := egPublish(t, id)
	if err != nil || out != "published" {
		t.Fatalf("publish: %v %q", err, out)
	}
	if got := asOwner(t, "SELECT state||'/'||result||'/'||items_passed||'/'||grade_status||'/'||(retry_after = published_at + interval '7 days')||'/'||(published_at IS NOT NULL) FROM exam_attempts WHERE id = '"+id+"'"); got != "published/not_yet/1/published/true/true" {
		t.Fatalf("attempt: %q", got)
	}
	if got := asOwner(t, "SELECT count(*) FROM role_passes WHERE attempt_id = '"+id+"'"); got != "0" {
		t.Fatalf("role pass on a Not yet: %q", got)
	}
	if got := asOwner(t, "SELECT kind||'/'||ref||'/'||to_address||'/'||(learner_id = '"+l+"') FROM email_outbox WHERE to_address = '"+egEmail+"'"); got != "E3/"+id+"/"+egEmail+"/true" {
		t.Fatalf("outbox: %q", got)
	}
	if got := asOwner(t, "SELECT kind||'/'||ref||'/'||title||'/'||url||'/'||push_state||'/'||(push_next_at IS NOT NULL) FROM inbox_items WHERE learner_id = '"+l+"'"); got != "exam/"+id+"/T: not yet//exam/et-role/pending/true" {
		t.Fatalf("inbox: %q", got)
	}
	egNotYetBody(t, l, id, "UTC")
	// Publishing again is refused: the attempt is no longer submitted.
	out, err = egPublish(t, id)
	egExpect(t, out, err, "the attempt is not submitted")
	// Results cannot be rewritten after publication.
	out, err = egAPI(t, "UPDATE exam_item_results SET passed = true WHERE attempt_id = '"+id+"'")
	egExpect(t, out, err, "the attempt is not waiting for its results")
}

func TestPublishAttemptPass(t *testing.T) {
	l := guardsFixture(t)
	id := egScored(t, l, true, true, false)

	// The flag on (seeded true): a pass waits and nothing is written.
	out, err := egPublish(t, id)
	if err != nil || out != "review" {
		t.Fatalf("publish with the flag on: %v %q", err, out)
	}
	if got := asOwner(t, "SELECT state||'/'||(result IS NULL)||'/'||(published_at IS NULL) FROM exam_attempts WHERE id = '"+id+"'"); got != "submitted/true/true" {
		t.Fatalf("attempt after review: %q", got)
	}
	if got := asOwner(t, "SELECT (SELECT count(*) FROM role_passes) + (SELECT count(*) FROM inbox_items WHERE learner_id = '"+l+"') + (SELECT count(*) FROM email_outbox WHERE to_address = '"+egEmail+"')"); got != "0" {
		t.Fatalf("rows written for review: %q", got)
	}
	// A missing, string or null value reads as true as well.
	for _, v := range []string{`'"false"'::jsonb`, `'null'::jsonb`, `'0'::jsonb`} {
		asOwner(t, "UPDATE system_flags SET value = "+v+" WHERE key = 'pass_review_required'")
		if out, err = egPublish(t, id); err != nil || out != "review" {
			t.Fatalf("flag %s: %v %q", v, err, out)
		}
	}
	asOwner(t, "DELETE FROM system_flags WHERE key = 'pass_review_required'")
	if out, err = egPublish(t, id); err != nil || out != "review" {
		t.Fatalf("flag missing: %v %q", err, out)
	}
	asOwner(t, "INSERT INTO system_flags (key, value) VALUES ('pass_review_required', 'false'::jsonb)")

	out, err = egPublish(t, id)
	if err != nil || out != "published" {
		t.Fatalf("publish with the flag off: %v %q", err, out)
	}
	if got := asOwner(t, "SELECT state||'/'||result||'/'||items_passed||'/'||(retry_after IS NULL) FROM exam_attempts WHERE id = '"+id+"'"); got != "published/passed/2/true" {
		t.Fatalf("attempt: %q", got)
	}
	if got := asOwner(t, "SELECT attempt_id = '"+id+"' AND learner_id = '"+l+"' AND exam_result = 'passed' FROM role_passes"); got != "t" {
		t.Fatalf("role pass: %q", got)
	}
	if got := asOwner(t, "SELECT kind FROM email_outbox WHERE to_address = '"+egEmail+"'"); got != "E2" {
		t.Fatalf("outbox: %q", got)
	}
	if got := asOwner(t, "SELECT title||'/'||url||'/'||push_state FROM inbox_items WHERE learner_id = '"+l+"'"); got != "You passed T//record/pending" {
		t.Fatalf("inbox: %q", got)
	}
	// The role pass pins the attempt's result.
	rejects(t, "result under a pass", "UPDATE exam_attempts SET result = 'not_yet' WHERE id = '"+id+"'", "the result of a published attempt does not change")
	rejects(t, "second pass for the role", "INSERT INTO role_passes (org_id, learner_id, role_id, attempt_id, exam_result) SELECT org_id, learner_id, role_id, id, 'passed' FROM exam_attempts WHERE id = '"+id+"'", "role_passes_learner_role_key")
}

func TestPublishAttemptPrefsAndAddress(t *testing.T) {
	l := guardsFixture(t)
	asOwner(t, "UPDATE system_flags SET value = 'false'::jsonb WHERE key = 'pass_review_required'")

	// A pass with the role_passed email off: no E2; push off: the inbox item is not pushed.
	asOwner(t, "INSERT INTO notification_prefs (org_id, learner_id, kind, push, email) SELECT org_id, id, 'role_passed', false, false FROM learners WHERE id = '"+l+"'")
	id := egScored(t, l, true, true, true)
	if out, err := egPublish(t, id); err != nil || out != "published" {
		t.Fatalf("publish: %v %q", err, out)
	}
	if got := asOwner(t, "SELECT (SELECT count(*) FROM email_outbox WHERE to_address = '"+egEmail+"') || '/' || (SELECT push_state FROM inbox_items WHERE learner_id = '"+l+"')"); got != "0/none" {
		t.Fatalf("prefs off: %q", got)
	}

	// A Not yet sends E3 whatever role_passed says, and its push follows the exam pref.
	asOwner(t, "INSERT INTO notification_prefs (org_id, learner_id, kind, push) SELECT org_id, id, 'exam', false FROM learners WHERE id = '"+l+"'")
	id = egScored(t, l, false, false, false)
	if out, err := egPublish(t, id); err != nil || out != "published" {
		t.Fatalf("publish: %v %q", err, out)
	}
	if got := asOwner(t, "SELECT (SELECT kind FROM email_outbox WHERE to_address = '"+egEmail+"') || '/' || (SELECT push_state FROM inbox_items WHERE learner_id = '"+l+"')"); got != "E3/none" {
		t.Fatalf("not yet with the exam push off: %q", got)
	}

	// No address: no mail row, the inbox item stays.
	asOwner(t, "UPDATE learners SET email = NULL WHERE id = '"+l+"'")
	asOwner(t, "DELETE FROM notification_prefs WHERE learner_id = '"+l+"'")
	id = egScored(t, l, true, true, true)
	asOwner(t, "UPDATE learners SET email = NULL WHERE id = '"+l+"'")
	if out, err := egPublish(t, id); err != nil || out != "published" {
		t.Fatalf("publish: %v %q", err, out)
	}
	if got := asOwner(t, "SELECT (SELECT count(*) FROM email_outbox WHERE kind IN ('E2', 'E3') AND ref = '"+id+"') || '/' || (SELECT count(*) FROM inbox_items WHERE learner_id = '"+l+"')"); got != "0/1" {
		t.Fatalf("no address: %q", got)
	}
}

// An operator's override wins over the scored value, in both directions.
func TestPublishAttemptOverrides(t *testing.T) {
	l := guardsFixture(t)
	asOwner(t, "UPDATE system_flags SET value = 'false'::jsonb WHERE key = 'pass_review_required'")
	asOwner(t, "DELETE FROM operators WHERE github_id = 424242")
	op := strings.Fields(asOwner(t, "INSERT INTO operators (github_id, github_login) VALUES (424242, 'guards-it') RETURNING id"))[0]
	t.Cleanup(func() {
		asOwner(t, "DELETE FROM exam_item_results WHERE overridden_by = '"+op+"'")
		asOwner(t, "DELETE FROM operators WHERE id = '"+op+"'")
	})

	id := egScored(t, l, true, false, false)
	asOwner(t, "UPDATE exam_item_results SET override_passed = true, overridden_by = '"+op+"', override_note = 'read it again' WHERE attempt_id = '"+id+"' AND item_code = 'reply'")
	if out, err := egPublish(t, id); err != nil || out != "published" {
		t.Fatalf("publish: %v %q", err, out)
	}
	if got := asOwner(t, "SELECT result||'/'||items_passed FROM exam_attempts WHERE id = '"+id+"'"); got != "passed/2" {
		t.Fatalf("override up: %q", got)
	}

	id = egScored(t, l, true, true, false)
	asOwner(t, "UPDATE exam_item_results SET override_passed = false, overridden_by = '"+op+"' WHERE attempt_id = '"+id+"' AND item_code = 'reply'")
	if out, err := egPublish(t, id); err != nil || out != "published" {
		t.Fatalf("publish: %v %q", err, out)
	}
	if got := asOwner(t, "SELECT result||'/'||items_passed FROM exam_attempts WHERE id = '"+id+"'"); got != "not_yet/1" {
		t.Fatalf("override down: %q", got)
	}
}

// void_attempt from every state (R65): the clock columns stay, the result goes, the machine stops, the pass is
// deleted, and a second call, a lost attempt and an unknown id are false.
func TestVoidAttemptFromEveryState(t *testing.T) {
	l := guardsFixture(t)
	passed := "'published', now(), now() + interval '1 hour', now(), now(), 'passed', 4, now(), 'published', " + snap
	cases := []struct {
		name, cols, vals, machine string
		pass                      bool
	}{
		{"preflight", "", "", "", false},
		{"preparing", egPrep, egPrepV, "preparing", false},
		{"running", egRun, egRunV, "running", false},
		{"paused", egPause, egPauseV, "running", false},
		{"submitted", egSub, egSubV, "", false},
		{"grade_pending", egSub, strings.Replace(egSubV, "'submitted'", "'grade_pending'", 1), "", false},
		{"published not yet", egPub, egPubV, "", false},
		{"published passed", egPub, passed, "", true},
		{"appealed", egPub, strings.Replace(passed, "'published'", "'appealed'", 1), "", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			egReset(t, l)
			id := egAttempt(t, l, c.cols, c.vals)
			if c.machine != "" {
				egMachine(t, l, id, c.machine, "", "0 seconds")
			}
			if c.pass {
				asOwner(t, "INSERT INTO role_passes (org_id, learner_id, role_id, attempt_id, exam_result) SELECT org_id, learner_id, role_id, id, 'passed' FROM exam_attempts WHERE id = '"+id+"'")
			}
			before := asOwner(t, "SELECT (started_at IS NULL)||'/'||(deadline IS NULL)||'/'||(submitted_at IS NULL)||'/'||coalesce(variant_id, '-')||'/'||(def_snapshot IS NULL) FROM exam_attempts WHERE id = '"+id+"'")
			if out, err := egAdmin(t, "SELECT void_attempt('"+id+"', 'operator correction', (SELECT state FROM exam_attempts WHERE id = '"+id+"'))"); err != nil || out != "t" {
				t.Fatalf("void: %v %q", err, out)
			}
			if got := asOwner(t, "SELECT state||'/'||(voided_at IS NOT NULL)||'/'||access||'/'||(result IS NULL)||'/'||(items_passed IS NULL)||'/'||(retry_after IS NULL)||'/'||(paused_at IS NULL) FROM exam_attempts WHERE id = '"+id+"'"); got != "voided/true/closed/true/true/true/true" {
				t.Fatalf("voided row: %q", got)
			}
			if got := asOwner(t, "SELECT (started_at IS NULL)||'/'||(deadline IS NULL)||'/'||(submitted_at IS NULL)||'/'||coalesce(variant_id, '-')||'/'||(def_snapshot IS NULL) FROM exam_attempts WHERE id = '"+id+"'"); got != before {
				t.Fatalf("kept columns: %q, was %q", got, before)
			}
			if got := asOwner(t, "SELECT count(*) FROM role_passes WHERE attempt_id = '"+id+"'"); got != "0" {
				t.Fatalf("role pass left: %q", got)
			}
			if c.machine != "" {
				if got := asOwner(t, "SELECT state||'/'||end_reason FROM machines WHERE attempt_id = '"+id+"'"); got != "stopping/voided" {
					t.Fatalf("machine: %q", got)
				}
			}
			if got := asOwner(t, "SELECT kind||'/'||title||'/'||url FROM inbox_items WHERE learner_id = '"+l+"' AND ref = '"+id+":void'"); got != "exam/Your exam attempt was voided//exam/et-role" {
				t.Fatalf("inbox: %q", got)
			}
			if got := asOwner(t, "SELECT count(*) FROM email_outbox WHERE to_address = '"+egEmail+"'"); got != "0" {
				t.Fatalf("a void sends no email: %q", got)
			}
			// The learner may start again at once, and the voided row is final.
			if out, err := egOwner(t, attempt(l, "", "")); err != nil {
				t.Fatalf("start again: %v %s", err, out)
			}
			if out, err := egAdmin(t, "SELECT void_attempt('"+id+"', 'again', (SELECT state FROM exam_attempts WHERE id = '"+id+"'))"); err != nil || out != "f" {
				t.Fatalf("second void: %v %q", err, out)
			}
		})
	}

	egReset(t, l)
	id := egAttempt(t, l, egLost, egLostV)
	if out, err := egAdmin(t, "SELECT void_attempt('"+id+"', 'r', (SELECT state FROM exam_attempts WHERE id = '"+id+"'))"); err != nil || out != "f" {
		t.Fatalf("void of a lost attempt: %v %q", err, out)
	}
	if got := egState(t, id); got != "lost" {
		t.Fatalf("lost attempt after a void: %q", got)
	}
	if out, err := egAdmin(t, "SELECT void_attempt('00000000-0000-0000-0000-000000000000', 'r', 'running')"); err != nil || out != "f" {
		t.Fatalf("void of an unknown attempt: %v %q", err, out)
	}
	for _, r := range []string{"''", "'   '", "NULL", "repeat('x', 501)"} {
		out, err := egAdmin(t, "SELECT void_attempt('"+id+"', "+r+", (SELECT state FROM exam_attempts WHERE id = '"+id+"'))")
		egExpect(t, out, err, "a void needs a reason")
	}
	if out, err := egAdmin(t, "SELECT void_attempt('"+id+"', repeat('x', 500), (SELECT state FROM exam_attempts WHERE id = '"+id+"'))"); err != nil || out != "f" {
		t.Fatalf("a 500-character reason: %v %q", err, out)
	}

	egReset(t, l)
	id = egAttempt(t, l, egRun, egRunV)
	out, err := egAdmin(t, "SELECT void_attempt('"+id+"', 'r', 'paused')")
	egExpect(t, out, err, "the attempt changed: it is running now")
	for _, st := range []string{"NULL", "''"} {
		out, err := egAdmin(t, "SELECT void_attempt('"+id+"', 'r', "+st+")")
		egExpect(t, out, err, "a void needs the state the operator saw")
	}
	if got := egState(t, id); got != "running" {
		t.Fatalf("state after refused voids: %q", got)
	}
}

// exam_rubrics reads the copy for dojo_api only, and every function is a definer with a pinned search_path.
func TestExamFunctionsPrivileges(t *testing.T) {
	l := guardsFixture(t)
	egReset(t, l)
	id := egAttempt(t, l, "", "")
	if out, err := egAPI(t, "SELECT exam_rubrics('"+id+"')"); err != nil || out != "" {
		t.Fatalf("rubrics before Start: %v %q", err, out)
	}
	if out, err := egAPI(t, "UPDATE exam_attempts SET state = 'preparing', variant_id = 'et-role/day-01', def_snapshot = '{}'::jsonb WHERE id = '"+id+"'"); err != nil {
		t.Fatalf("start: %v %s", err, out)
	}
	if out, err := egAPI(t, "SELECT exam_rubrics('"+id+"')"); err != nil || out != `{"reply": ["r1", "r2"]}` {
		t.Fatalf("rubrics: %v %q", err, out)
	}
	if out, err := egAdmin(t, "SELECT exam_rubrics('"+id+"')"); err == nil || !strings.Contains(out, "permission denied") {
		t.Fatalf("dojo_admin rubrics: %v %q", err, out)
	}

	if got := asOwner(t, "SELECT string_agg(has_function_privilege('dojo_api', p.oid, 'EXECUTE')::text || '/' || has_function_privilege('dojo_admin', p.oid, 'EXECUTE')::text, ',' ORDER BY p.proname) "+
		"FROM pg_proc p WHERE p.proname IN ('publish_attempt', 'void_attempt', 'exam_rubrics')"); got != "true/false,true/false,false/true" {
		t.Fatalf("execute grants (exam_rubrics, publish_attempt, void_attempt): %q", got)
	}
	if got := asOwner(t, "SELECT count(*) FROM pg_proc p WHERE p.proname IN ('publish_attempt', 'void_attempt', 'exam_rubrics') AND p.prosecdef "+
		"AND p.proconfig = ARRAY['search_path=pg_catalog, public, pg_temp'] AND pg_get_userbyid(p.proowner) = 'dojo'"); got != "3" {
		t.Fatalf("definer functions with a pinned search_path: %q", got)
	}

	// A role that holds only the PUBLIC rights cannot run any of them.
	_, _ = egOwner(t, "DROP OWNED BY it_public_only")
	if out, err := egOwner(t, "DROP ROLE IF EXISTS it_public_only"); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	asOwner(t, "CREATE ROLE it_public_only")
	t.Cleanup(func() { asOwner(t, "DROP OWNED BY it_public_only"); asOwner(t, "DROP ROLE it_public_only") })
	for _, sql := range []string{
		"SELECT publish_attempt('" + id + "')",
		"SELECT void_attempt('" + id + "', 'r', 'running')",
		"SELECT exam_rubrics('" + id + "')",
	} {
		out, err := egOwner(t, "SET ROLE it_public_only; "+sql)
		if err == nil || !strings.Contains(out, "permission denied for function") {
			t.Fatalf("%s as a PUBLIC-only role: %v %q", sql, err, out)
		}
	}
	// dojo_api cannot void.
	if out, err := egAPI(t, "SELECT void_attempt('"+id+"', 'r', (SELECT state FROM exam_attempts WHERE id = '"+id+"'))"); err == nil || !strings.Contains(out, "permission denied for function") {
		t.Fatalf("dojo_api void: %v %q", err, out)
	}
}

// The inbox accepts the exam kind and nothing else new.
func TestInboxExamKind(t *testing.T) {
	l := guardsFixture(t)
	ins := func(kind string) string {
		return "INSERT INTO inbox_items (org_id, learner_id, kind, ref, title, body, url) SELECT org_id, id, '" + kind + "', 'r', 't', 'b', '/x' FROM learners WHERE id = '" + l + "'"
	}
	if out, err := egAPI(t, ins("exam")); err != nil {
		t.Fatalf("exam kind: %v %s", err, out)
	}
	rejects(t, "unknown kind", ins("other"), "inbox_items_kind_check")
	asOwner(t, "DELETE FROM inbox_items WHERE learner_id = '"+l+"'")
	if got := asOwner(t, "SELECT value::text FROM system_flags WHERE key = 'pass_review_required'"); got != "true" {
		t.Fatalf("pass_review_required seed: %q", got)
	}
}

// Races (two sessions). Each holds one side open with pg_sleep inside a transaction and runs the other side
// meanwhile; the second must wait for the first to commit and then see its result.
func egRace(t *testing.T, holdRole, holdPW, holdSQL, otherRole, otherPW, otherSQL string) (string, error, time.Duration) {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		_, err := psqlAs(t, holdRole, holdPW, "BEGIN; "+holdSQL+"; SELECT pg_sleep(3); COMMIT")
		done <- err
	}()
	time.Sleep(1 * time.Second)
	start := time.Now()
	out, err := psqlAs(t, otherRole, otherPW, otherSQL)
	waited := time.Since(start)
	if herr := <-done; herr != nil {
		t.Fatalf("holding session: %v", herr)
	}
	return out, err, waited
}

func TestExamGuardRaces(t *testing.T) {
	l := guardsFixture(t)
	apiPW, adminPW := envExample(t, "DOJO_API_DB_PASSWORD"), envExample(t, "DOJO_ADMIN_DB_PASSWORD")

	t.Run("a submit waits for a void and is refused", func(t *testing.T) {
		egReset(t, l)
		id := egAttempt(t, l, egRun, egRunV)
		out, err, waited := egRace(t, "dojo_admin", adminPW, "SELECT void_attempt('"+id+"', 'r', (SELECT state FROM exam_attempts WHERE id = '"+id+"'))",
			"dojo_api", apiPW, "UPDATE exam_attempts SET state = 'submitted', submitted_at = now(), submit_reason = 'learner' WHERE id = '"+id+"'")
		egExpect(t, out, err, "an attempt in voided cannot move")
		if waited < 1500*time.Millisecond {
			t.Fatalf("the submit did not wait for the void: %v", waited)
		}
		if got := egState(t, id); got != "voided" {
			t.Fatalf("state: %q", got)
		}
	})

	t.Run("a void waits for a pause and refuses the state it expected", func(t *testing.T) {
		egReset(t, l)
		id := egAttempt(t, l, egRun, egRunV)
		out, err, waited := egRace(t, "dojo_api", apiPW, "UPDATE exam_attempts SET state = 'paused', paused_at = now() WHERE id = '"+id+"'",
			"dojo_admin", adminPW, "SELECT void_attempt('"+id+"', 'r', 'running')")
		egExpect(t, out, err, "the attempt changed: it is paused now")
		if waited < 1500*time.Millisecond {
			t.Fatalf("the void did not wait for the pause: %v", waited)
		}
		if got := egState(t, id); got != "paused" {
			t.Fatalf("state: %q", got)
		}
	})

	t.Run("a delete waits for a Start and is refused", func(t *testing.T) {
		egReset(t, l)
		id := egAttempt(t, l, "", "")
		out, err, waited := egRace(t, "dojo_api", apiPW,
			"UPDATE exam_attempts SET state = 'preparing', variant_id = 'et-role/day-01', def_snapshot = '{}'::jsonb WHERE id = '"+id+"'",
			"dojo_api", apiPW, "DELETE FROM exam_attempts WHERE id = '"+id+"'")
		egExpect(t, out, err, "only a preflight attempt can be deleted")
		if waited < 1500*time.Millisecond {
			t.Fatalf("the delete did not wait for the Start: %v", waited)
		}
		if got := egState(t, id); got != "preparing" {
			t.Fatalf("state: %q", got)
		}
	})

	t.Run("a lost move waits for a submit and is refused", func(t *testing.T) {
		egReset(t, l)
		id := egAttempt(t, l, egRun, egRunV)
		egMachine(t, l, id, "failed", "lost", "0 seconds")
		// With the disk detached a submitted attempt cannot be lost (R78); before the submit the move was refused as well.
		asOwner(t, "INSERT INTO teardown_jobs (kind, resource_id, attempt_id, detached_at) VALUES ('disk', 'ck-it-race', '"+id+"', now())")
		t.Cleanup(func() { asOwner(t, "DELETE FROM teardown_jobs WHERE resource_id = 'ck-it-race'") })
		out, err, waited := egRace(t, "dojo_api", apiPW,
			"UPDATE exam_attempts SET state = 'submitted', submitted_at = now(), submit_reason = 'learner' WHERE id = '"+id+"'",
			"dojo_api", apiPW, "UPDATE exam_attempts SET state = 'lost', lost_at = now(), access = 'closed' WHERE id = '"+id+"'")
		egExpect(t, out, err, "the disk of the attempt is detached")
		if waited < 1500*time.Millisecond {
			t.Fatalf("the lost move did not wait for the submit: %v", waited)
		}
	})

	t.Run("a result write waits for a publication and is refused", func(t *testing.T) {
		id := egScored(t, l, true, false, false)
		out, err, waited := egRace(t, "dojo_api", apiPW, "SELECT publish_attempt('"+id+"')",
			"dojo_api", apiPW, "UPDATE exam_item_results SET passed = true WHERE attempt_id = '"+id+"' AND item_code = 'reply'")
		egExpect(t, out, err, "the attempt is not waiting for its results")
		if waited < 1500*time.Millisecond {
			t.Fatalf("the result write did not wait for the publication: %v", waited)
		}
		if got := asOwner(t, "SELECT result FROM exam_attempts WHERE id = '"+id+"'"); got != "not_yet" {
			t.Fatalf("result: %q", got)
		}
	})

	t.Run("a publication waits for a void and publishes nothing", func(t *testing.T) {
		id := egScored(t, l, true, true, true)
		asOwner(t, "UPDATE system_flags SET value = 'false'::jsonb WHERE key = 'pass_review_required'")
		out, err, waited := egRace(t, "dojo_admin", adminPW, "SELECT void_attempt('"+id+"', 'r', (SELECT state FROM exam_attempts WHERE id = '"+id+"'))",
			"dojo_api", apiPW, "SELECT publish_attempt('"+id+"')")
		egExpect(t, out, err, "the attempt is not submitted")
		if waited < 1500*time.Millisecond {
			t.Fatalf("the publication did not wait for the void: %v", waited)
		}
		if got := asOwner(t, "SELECT count(*) FROM role_passes WHERE attempt_id = '"+id+"'"); got != "0" {
			t.Fatalf("role pass after a voided publication: %q", got)
		}
	})

	t.Run("a void that saw submitted waits for a publication and is refused", func(t *testing.T) {
		id := egScored(t, l, true, true, true)
		asOwner(t, "UPDATE system_flags SET value = 'false'::jsonb WHERE key = 'pass_review_required'")
		out, err, waited := egRace(t, "dojo_api", apiPW, "SELECT publish_attempt('"+id+"')",
			"dojo_admin", adminPW, "SELECT void_attempt('"+id+"', 'r', 'submitted')")
		egExpect(t, out, err, "the attempt changed: it is published now")
		if waited < 1500*time.Millisecond {
			t.Fatalf("the void did not wait for the publication: %v", waited)
		}
		if got := asOwner(t, "SELECT state||'/'||(SELECT count(*) FROM role_passes WHERE attempt_id = '"+id+"') FROM exam_attempts WHERE id = '"+id+"'"); got != "published/1" {
			t.Fatalf("after publish then a stale void: %q", got)
		}
	})

	t.Run("a void that saw published waits for a publication and deletes its pass", func(t *testing.T) {
		id := egScored(t, l, true, true, true)
		asOwner(t, "UPDATE system_flags SET value = 'false'::jsonb WHERE key = 'pass_review_required'")
		out, err, waited := egRace(t, "dojo_api", apiPW, "SELECT publish_attempt('"+id+"')",
			"dojo_admin", adminPW, "SELECT void_attempt('"+id+"', 'r', 'published')")
		egExpect(t, out, err, "")
		if out != "t" || waited < 1500*time.Millisecond {
			t.Fatalf("void after a publication: %q after %v", out, waited)
		}
		if got := asOwner(t, "SELECT state||'/'||(SELECT count(*) FROM role_passes WHERE attempt_id = '"+id+"') FROM exam_attempts WHERE id = '"+id+"'"); got != "voided/0" {
			t.Fatalf("after publish then void: %q", got)
		}
	})
}

// egNotYetBody checks the inbox body of a published Not yet against Go's own rendering of retry_after in the zone:
// "1 of 3 items held, 2 were needed. You can take it again from 11 December 2026, 14:30."
func egNotYetBody(t *testing.T, l, id, zone string) {
	t.Helper()
	retry := asOwner(t, "SELECT to_char(retry_after AT TIME ZONE 'UTC', 'YYYY-MM-DD\"T\"HH24:MI:SS\"Z\"') FROM exam_attempts WHERE id = '"+id+"'")
	at, err := time.Parse(time.RFC3339, retry)
	if err != nil {
		t.Fatalf("retry_after %q: %v", retry, err)
	}
	loc, err := time.LoadLocation(zone)
	if err != nil {
		t.Fatal(err)
	}
	want := "1 of 3 items held, 2 were needed. You can take it again from " + at.In(loc).Format("2 January 2006, 15:04") + "."
	if got := asOwner(t, "SELECT body FROM inbox_items WHERE learner_id = '"+l+"' AND ref = '"+id+"'"); got != want {
		t.Fatalf("not yet body in %s: %q, want %q", zone, got, want)
	}
}

func TestPublishAttemptNotYetBodyZones(t *testing.T) {
	l := guardsFixture(t)
	for _, c := range []struct{ name, set, zone string }{
		{"unset zone reads as UTC", "NULL", "UTC"},
		{"Europe/Madrid", "'Europe/Madrid'", "Europe/Madrid"},
		{"an unknown zone reads as UTC", "'Not/AZone'", "UTC"},
	} {
		t.Run(c.name, func(t *testing.T) {
			id := egScored(t, l, true, false, false)
			asOwner(t, "UPDATE learners SET time_zone = "+c.set+" WHERE id = '"+l+"'")
			if out, err := egPublish(t, id); err != nil || out != "published" {
				t.Fatalf("publish: %v %q", err, out)
			}
			egNotYetBody(t, l, id, c.zone)
		})
	}
}
