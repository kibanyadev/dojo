//go:build integration

package server_test

import (
	"os"
	"strings"
	"testing"
	"time"
)

// Migration 00040 (design 3.13, R66): exam_tombstones, prune_exam_tombstones() and the delete_learner() that
// writes the tombstone and clears the learner's machine rows before the learner. Fixtures come from guardsFixture
// (exam_guards_integration_test.go).

// tombLearner replaces the fixture learner: a learner of the same GitHub id with no rows of its own.
func tombLearner(t *testing.T) string {
	t.Helper()
	asOwner(t, "DELETE FROM machines WHERE learner_id IN (SELECT id FROM learners WHERE github_id = "+machinesGH+")")
	asOwner(t, "DELETE FROM learners WHERE github_id = "+machinesGH)
	asOwner(t, "DELETE FROM exam_tombstones WHERE github_id = "+machinesGH)
	id := asOwner(t, "INSERT INTO learners (org_id, github_id, github_login, username, email, age_confirmed_at, terms_accepted_at, terms_version) "+
		"SELECT id, "+machinesGH+", 'machines-it', 'machines-it', '"+egEmail+"', now(), now(), '2026-11-20' FROM orgs WHERE slug = 'public' RETURNING id")
	return strings.Fields(id)[0]
}

func tombFixture(t *testing.T) string {
	t.Helper()
	guardsFixture(t)
	t.Cleanup(func() { asOwner(t, "DELETE FROM exam_tombstones WHERE github_id = "+machinesGH) })
	return tombLearner(t)
}

// tombWait is the tombstone's wait of the fixture learner as a rounded number of hours from now, "none" for no row.
func tombWait(t *testing.T) string {
	t.Helper()
	got := asOwner(t, "SELECT coalesce((SELECT round(extract(epoch FROM retry_after - now()) / 3600)::text FROM exam_tombstones "+
		"WHERE github_id = "+machinesGH+" AND role_id = (SELECT id FROM roles WHERE slug = 'et-role')), 'none')")
	return got
}

func TestExamTombstonesTable(t *testing.T) {
	tombFixture(t)
	if got := asOwner(t, "SELECT string_agg(has_table_privilege(r, 'exam_tombstones', 'SELECT')::text || '/' || "+
		"has_table_privilege(r, 'exam_tombstones', 'INSERT')::text || '/' || has_table_privilege(r, 'exam_tombstones', 'UPDATE')::text || '/' || "+
		"has_table_privilege(r, 'exam_tombstones', 'DELETE')::text, ',' ORDER BY r) FROM unnest(ARRAY['dojo_api', 'dojo_admin']) r"); got != "true/false/false/false,true/false/false/false" {
		t.Fatalf("table privileges (dojo_admin, dojo_api): %q", got)
	}
	out, err := egAPI(t, "INSERT INTO exam_tombstones (org_id, github_id, role_id, retry_after) SELECT o.id, 1, r.id, now() FROM orgs o, roles r WHERE o.slug = 'public' AND r.slug = 'et-role'")
	egExpect(t, out, err, "permission denied")
	asOwner(t, "INSERT INTO exam_tombstones (org_id, github_id, role_id, retry_after) SELECT o.id, 1, r.id, now() FROM orgs o, roles r WHERE o.slug = 'public' AND r.slug = 'et-role'")
	defer asOwner(t, "DELETE FROM exam_tombstones WHERE github_id = 1")
	out, err = egOwner(t, "INSERT INTO exam_tombstones (org_id, github_id, role_id, retry_after) SELECT o.id, 1, r.id, now() FROM orgs o, roles r WHERE o.slug = 'public' AND r.slug = 'et-role'")
	egExpect(t, out, err, "exam_tombstones_github_role_key")
	if out, err := egAPI(t, "SELECT count(*) FROM exam_tombstones WHERE github_id = 1"); err != nil || out != "1" {
		t.Fatalf("dojo_api read: %v %q", err, out)
	}
	if out, err := egAdmin(t, "SELECT count(*) FROM exam_tombstones WHERE github_id = 1"); err != nil || out != "1" {
		t.Fatalf("dojo_admin read: %v %q", err, out)
	}
}

func TestPruneExamTombstones(t *testing.T) {
	tombFixture(t)
	for gh, when := range map[string]string{"11": "now() - interval '1 second'", "12": "now() + interval '1 hour'"} {
		asOwner(t, "INSERT INTO exam_tombstones (org_id, github_id, role_id, retry_after) SELECT o.id, "+gh+", r.id, "+when+
			" FROM orgs o, roles r WHERE o.slug = 'public' AND r.slug = 'et-role'")
	}
	defer asOwner(t, "DELETE FROM exam_tombstones WHERE github_id IN (11, 12)")
	if got := asOwner(t, "SELECT prune_exam_tombstones()"); got != "1" {
		t.Fatalf("first prune: %q", got)
	}
	if got := asOwner(t, "SELECT prune_exam_tombstones()"); got != "0" {
		t.Fatalf("second prune: %q", got)
	}
	if got := asOwner(t, "SELECT string_agg(github_id::text, ',') FROM exam_tombstones WHERE github_id IN (11, 12)"); got != "12" {
		t.Fatalf("rows kept: %q", got)
	}
	for _, role := range []string{"dojo_api", "dojo_admin", "public"} {
		if got := asOwner(t, "SELECT has_function_privilege('"+role+"', 'prune_exam_tombstones()', 'EXECUTE')"); got != "f" {
			t.Fatalf("%s can execute prune_exam_tombstones(): %q", role, got)
		}
	}
	nightly, err := os.ReadFile("../../db/jobs/nightly.sql")
	if err != nil || !strings.Contains(string(nightly), "SELECT prune_exam_tombstones()") {
		t.Fatalf("nightly.sql does not call prune_exam_tombstones(): %v", err)
	}
}

func TestDeleteLearnerDuringExamWritesTombstone(t *testing.T) {
	l := tombFixture(t)
	for _, c := range []struct {
		name, attemptCols, attemptVals, machine string
	}{
		{"running", egRun, egRunV, "running"},
		{"preparing", egPrep, egPrepV, "preparing"},
		{"paused", egPause, egPauseV, "paused"},
	} {
		t.Run(c.name, func(t *testing.T) {
			l = tombLearner(t)
			id := egAttempt(t, l, c.attemptCols, c.attemptVals)
			egMachine(t, l, id, c.machine, "", "1 minute")
			if c.machine == "running" {
				asOwner(t, "INSERT INTO exam_artifacts (org_id, attempt_id, item_code, body) SELECT org_id, id, 'reply', 'x' FROM exam_attempts WHERE id = '"+id+"'")
			}
			// The live exam row is held by its CHECK (machines_exam_shape); R66 deletes it before the learner.
			if c.machine != "paused" {
				out, err := egOwner(t, "UPDATE machines SET attempt_id = NULL WHERE attempt_id = '"+id+"'")
				egExpect(t, out, err, "machines_exam_shape")
			}
			if out, err := egAPI(t, "SELECT delete_learner('"+l+"')"); err != nil || out != "t" {
				t.Fatalf("delete_learner: %v %q", err, out)
			}
			if got := tombWait(t); got != "168" {
				t.Fatalf("tombstone wait in hours: %q, want 168", got)
			}
			for _, q := range []string{
				"SELECT count(*) FROM machines WHERE learner_id = '" + l + "' OR attempt_id = '" + id + "'",
				"SELECT count(*) FROM exam_attempts WHERE learner_id = '" + l + "'",
				"SELECT count(*) FROM exam_attempt_rubrics WHERE attempt_id = '" + id + "'",
				"SELECT count(*) FROM exam_artifacts WHERE attempt_id = '" + id + "'",
				"SELECT count(*) FROM learners WHERE id = '" + l + "'",
			} {
				if got := asOwner(t, q); got != "0" {
					t.Fatalf("%s: %q, want 0", q, got)
				}
			}
			if got := asOwner(t, "SELECT count(*) FROM exam_tombstones WHERE github_id = "+machinesGH); got != "1" {
				t.Fatalf("tombstone rows: %q", got)
			}
		})
	}
}

func TestDeleteLearnerTombstoneRules(t *testing.T) {
	tombFixture(t)
	const published = "state, started_at, deadline, submitted_at, defend_closed_at, result, items_passed, published_at, grade_status, retry_after, " + snapCols
	pub := func(result, retry string) string {
		return "'published', now() - interval '1 day', now() + interval '1 hour', now(), now(), '" + result + "', 1, now(), 'published', " + retry + ", " + snap
	}
	for _, c := range []struct {
		name  string
		build func(t *testing.T, l string)
		want  string
	}{
		{"preflight has not started", func(t *testing.T, l string) { egAttempt(t, l, "", "") }, "none"},
		{"lost writes none", func(t *testing.T, l string) { egAttempt(t, l, egLost, egLostV) }, "none"},
		{"submitted", func(t *testing.T, l string) { egAttempt(t, l, egSub, egSubV) }, "168"},
		{"grade_pending", func(t *testing.T, l string) {
			egAttempt(t, l, "state, started_at, deadline, submitted_at, defend_closed_at, "+snapCols,
				"'grade_pending', now(), now() + interval '1 hour', now(), now(), "+snap)
		}, "168"},
		{"running Not yet wait", func(t *testing.T, l string) {
			egAttempt(t, l, published, pub("not_yet", "now() + interval '3 days'"))
		}, "72"},
		{"elapsed Not yet wait", func(t *testing.T, l string) {
			egAttempt(t, l, published, pub("not_yet", "now() - interval '1 minute'"))
		}, "none"},
		{"passed", func(t *testing.T, l string) {
			egAttempt(t, l, published, pub("passed", "NULL"))
		}, "none"},
		{"open attempt over a running wait takes the later", func(t *testing.T, l string) {
			egAttempt(t, l, published, pub("not_yet", "now() + interval '2 days'"))
			egAttempt(t, l, egRun, egRunV)
		}, "168"},
		{"a longer running wait beats the open attempt", func(t *testing.T, l string) {
			egAttempt(t, l, published, pub("not_yet", "now() + interval '10 days'"))
			egAttempt(t, l, egRun, egRunV)
		}, "240"},
	} {
		t.Run(c.name, func(t *testing.T) {
			l := tombLearner(t)
			c.build(t, l)
			if got := asOwner(t, "SELECT delete_learner('"+l+"')"); got != "t" {
				t.Fatalf("delete_learner: %q", got)
			}
			if got := tombWait(t); got != c.want {
				t.Fatalf("tombstone wait in hours: %q, want %q", got, c.want)
			}
		})
	}

	t.Run("an existing tombstone keeps the later date", func(t *testing.T) {
		for _, c := range []struct{ existing, want string }{{"now() + interval '30 days'", "720"}, {"now() + interval '1 day'", "168"}} {
			l := tombLearner(t)
			asOwner(t, "INSERT INTO exam_tombstones (org_id, github_id, role_id, retry_after) SELECT o.id, "+machinesGH+", r.id, "+c.existing+
				" FROM orgs o, roles r WHERE o.slug = 'public' AND r.slug = 'et-role'")
			egAttempt(t, l, egRun, egRunV)
			if got := asOwner(t, "SELECT delete_learner('"+l+"')"); got != "t" {
				t.Fatalf("delete_learner: %q", got)
			}
			if got := tombWait(t); got != c.want {
				t.Fatalf("existing %s: wait %q, want %q", c.existing, got, c.want)
			}
		}
	})

	t.Run("a machine row of the attempt under another learner goes too", func(t *testing.T) {
		l := tombLearner(t)
		id := egAttempt(t, l, egRun, egRunV)
		other := asOwner(t, "INSERT INTO learners (org_id, github_id, github_login, username, age_confirmed_at, terms_accepted_at, terms_version) "+
			"SELECT id, 920000077, 'tomb-other', 'tomb-other', now(), now(), '2026-11-20' FROM orgs WHERE slug = 'public' RETURNING id")
		other = strings.Fields(other)[0]
		defer asOwner(t, "DELETE FROM learners WHERE github_id = 920000077")
		egMachine(t, other, id, "stopping", "canceled", "1 minute")
		if got := asOwner(t, "SELECT delete_learner('"+l+"')"); got != "t" {
			t.Fatalf("delete_learner: %q", got)
		}
		if got := asOwner(t, "SELECT count(*) FROM machines WHERE attempt_id = '"+id+"'"); got != "0" {
			t.Fatalf("machine rows of the attempt left: %q", got)
		}
	})

	t.Run("one tombstone per role", func(t *testing.T) {
		l := tombLearner(t)
		egAttempt(t, l, egRun, egRunV)
		asOwner(t, "INSERT INTO exam_attempts (org_id, learner_id, role_id, state, started_at, deadline, submitted_at, defend_closed_at, result, items_passed, published_at, grade_status, retry_after, "+snapCols+") "+
			"SELECT l.org_id, l.id, r.id, 'published', now() - interval '1 day', now() + interval '1 hour', now(), now(), 'not_yet', 1, now(), 'published', now() + interval '3 days', 'et-other/day-01', '{}'::jsonb "+
			"FROM learners l, roles r WHERE l.id = '"+l+"' AND r.slug = 'et-other'")
		asOwner(t, "SELECT delete_learner('"+l+"')")
		if got := asOwner(t, "SELECT count(*) FROM exam_tombstones WHERE github_id = "+machinesGH); got != "2" {
			t.Fatalf("tombstones: %q, want 2", got)
		}
	})
}

// The R66 path through the learner delete holds the learner row, then the attempt rows, then the machine rows, so it
// serializes with the other exam transactions instead of deadlocking with them.
func TestDeleteLearnerExamRaces(t *testing.T) {
	l := tombFixture(t)
	apiPW, adminPW := envExample(t, "DOJO_API_DB_PASSWORD"), envExample(t, "DOJO_ADMIN_DB_PASSWORD")

	t.Run("a void waits for the delete and finds nothing", func(t *testing.T) {
		l = tombLearner(t)
		id := egAttempt(t, l, egRun, egRunV)
		egMachine(t, l, id, "running", "", "1 minute")
		out, err, waited := egRace(t, "dojo_api", apiPW, "SELECT delete_learner('"+l+"')",
			"dojo_admin", adminPW, "SELECT void_attempt('"+id+"', 'r', (SELECT state FROM exam_attempts WHERE id = '"+id+"'))")
		egExpect(t, out, err, "")
		if out != "f" || waited < 1500*time.Millisecond {
			t.Fatalf("void during the delete: %q after %v", out, waited)
		}
		if got := tombWait(t); got != "168" {
			t.Fatalf("tombstone wait: %q", got)
		}
	})

	t.Run("a delete waits for a void and writes no tombstone", func(t *testing.T) {
		l = tombLearner(t)
		id := egAttempt(t, l, egRun, egRunV)
		egMachine(t, l, id, "running", "", "1 minute")
		out, err, waited := egRace(t, "dojo_admin", adminPW, "SELECT void_attempt('"+id+"', 'r', (SELECT state FROM exam_attempts WHERE id = '"+id+"'))",
			"dojo_api", apiPW, "SELECT delete_learner('"+l+"')")
		egExpect(t, out, err, "")
		if out != "t" || waited < 1500*time.Millisecond {
			t.Fatalf("delete after a void: %q after %v", out, waited)
		}
		if got := tombWait(t); got != "none" {
			t.Fatalf("tombstone after a void: %q", got)
		}
		if got := asOwner(t, "SELECT count(*) FROM machines WHERE attempt_id = '"+id+"'"); got != "0" {
			t.Fatalf("machine rows left: %q", got)
		}
	})

	t.Run("a submit waits for the delete and updates nothing", func(t *testing.T) {
		l = tombLearner(t)
		id := egAttempt(t, l, egRun, egRunV)
		egMachine(t, l, id, "running", "", "1 minute")
		out, err, waited := egRace(t, "dojo_api", apiPW, "SELECT delete_learner('"+l+"')",
			"dojo_api", apiPW, "UPDATE exam_attempts SET state = 'submitted', submitted_at = now(), submit_reason = 'learner' WHERE id = '"+id+"'")
		egExpect(t, out, err, "")
		if waited < 1500*time.Millisecond {
			t.Fatalf("the submit did not wait for the delete: %v", waited)
		}
		if got := asOwner(t, "SELECT count(*) FROM exam_attempts WHERE id = '"+id+"'"); got != "0" {
			t.Fatalf("attempt left: %q", got)
		}
	})
}
