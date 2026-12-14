//go:build integration

package server_test

import (
	"strings"
	"testing"
)

// Migration 00046 (design 3.14, R71, R78, R81): checking machines, defend_opened_at and the submitted to lost move.
// Fixtures come from guardsFixture.

func ckCleanup(t *testing.T) {
	t.Helper()
	t.Cleanup(func() { asOwner(t, "DELETE FROM teardown_jobs WHERE resource_id LIKE 'ck-it-%'") })
}

func TestCheckingMachineShapeAndIndex(t *testing.T) {
	quietMachines(t)
	l := guardsFixture(t)
	egReset(t, l)
	id := egAttempt(t, l, egSub, egSubV)

	rejects(t, "checking without attempt", machineSQL(l, "kind, state", "'exam', 'checking'"), "machines_exam_shape")
	asOwner(t, machineSQL(l, "kind, state, attempt_id", "'exam', 'checking', '"+id+"'"))
	for _, st := range []string{"running", "stopping", "paused", "checking"} {
		extra := ""
		if st == "stopping" {
			extra = ", 'submitted'"
		}
		cols := "kind, state, attempt_id"
		if extra != "" {
			cols += ", end_reason"
		}
		rejects(t, "second machine "+st, machineSQL(l, cols, "'exam', '"+st+"', '"+id+"'"+extra), "machines_one_per_attempt_idx")
	}
	asOwner(t, "UPDATE machines SET state = 'stopping', end_reason = 'submitted' WHERE attempt_id = '"+id+"'")
	asOwner(t, "UPDATE machines SET state = 'destroyed', ended_at = now() WHERE attempt_id = '"+id+"'")
	asOwner(t, machineSQL(l, "kind, state, attempt_id", "'exam', 'checking', '"+id+"'"))
}

func TestCheckingClosesHostedSession(t *testing.T) {
	quietMachines(t)
	l := guardsFixture(t)
	for _, from := range []string{"running", "ready"} {
		t.Run(from, func(t *testing.T) {
			egReset(t, l)
			asOwner(t, "DELETE FROM hosted_sessions WHERE learner_id = '"+l+"'")
			id := egAttempt(t, l, egRun, egRunV)
			m := strings.Fields(asOwner(t, machineSQL(l, "kind, state, attempt_id", "'exam', '"+from+"', '"+id+"'")+" RETURNING id"))[0]
			asOwner(t, "INSERT INTO hosted_sessions (org_id, learner_id, machine_id, started_at, counted_as) SELECT org_id, id, '"+m+"', now() - interval '5 minutes', 'exam' FROM learners WHERE id = '"+l+"'")
			out, err := egAPI(t, "UPDATE machines SET state = 'checking' WHERE id = '"+m+"'")
			egExpect(t, out, err, "")
			if got := asOwner(t, "SELECT (ended_at IS NOT NULL) || '/' || (seconds >= 299) FROM hosted_sessions WHERE machine_id = '"+m+"'"); got != "true/true" {
				t.Fatalf("session after checking: %q", got)
			}
			// Moving on from checking to stopping finds nothing open and changes nothing.
			out, err = egAPI(t, "UPDATE machines SET state = 'stopping', end_reason = 'submitted' WHERE id = '"+m+"'")
			egExpect(t, out, err, "")
		})
	}
	asOwner(t, "DELETE FROM hosted_sessions WHERE learner_id = '"+l+"'")
}

func TestDefendOpenedAtCheck(t *testing.T) {
	l := guardsFixture(t)
	egReset(t, l)
	const open = ", defend_opened_at"
	rejects(t, "preflight", attempt(l, "defend_opened_at", "now()"), "exam_attempts_defend_opened_at")
	rejects(t, "preparing", attempt(l, egPrep+open, egPrepV+", now()"), "exam_attempts_defend_opened_at")
	rejects(t, "running", attempt(l, egRun+open, egRunV+", now()"), "exam_attempts_defend_opened_at")
	rejects(t, "paused", attempt(l, egPause+open, egPauseV+", now()"), "exam_attempts_defend_opened_at")
	id := egAttempt(t, l, egSub+open, egSubV+", now()")
	asOwner(t, "DELETE FROM exam_attempts WHERE id = '"+id+"'")
	id = egAttempt(t, l, egSub, egSubV)
	out, err := egAPI(t, "UPDATE exam_attempts SET defend_opened_at = now() WHERE id = '"+id+"'")
	egExpect(t, out, err, "")
	out, err = egAdmin(t, "UPDATE exam_attempts SET defend_opened_at = NULL WHERE id = '"+id+"'")
	egExpect(t, out, err, "permission denied")
	asOwner(t, "DELETE FROM exam_attempts WHERE id = '"+id+"'")
	for _, c := range []struct{ name, cols, vals string }{
		{"lost", egLost + open, egLostV + ", now()"},
		{"voided", "state, voided_at, " + snapCols + open, "'voided', now(), " + snap + ", now()"},
	} {
		t.Run(c.name, func(t *testing.T) {
			asOwner(t, "DELETE FROM exam_attempts WHERE id = '"+egAttempt(t, l, c.cols, c.vals)+"'")
		})
	}
}

// R78: the guard's submitted to lost move.
func TestExamAttemptGuardSubmittedToLost(t *testing.T) {
	l := guardsFixture(t)
	ckCleanup(t)
	const toLost = "UPDATE exam_attempts SET state = 'lost', lost_at = now(), access = 'closed' WHERE id = '$ID'"
	cases := []struct {
		name     string
		machines [][3]string // state, end_reason, age
		job      string      // "", "open" (detached_at null) or "detached"
		want     string
	}{
		{"lost, no job", [][3]string{{"failed", "lost", "0 seconds"}}, "", ""},
		{"expired, no job", [][3]string{{"destroyed", "expired", "0 seconds"}}, "", ""},
		{"lost, job not detached", [][3]string{{"failed", "lost", "0 seconds"}}, "open", ""},
		{"expired stopping, job not detached", [][3]string{{"stopping", "expired", "0 seconds"}}, "open", ""},
		{"lost, disk detached", [][3]string{{"failed", "lost", "0 seconds"}}, "detached", "the disk of the attempt is detached"},
		{"expired, disk detached", [][3]string{{"destroyed", "expired", "0 seconds"}}, "detached", "the disk of the attempt is detached"},
		{"healthy checking", [][3]string{{"checking", "", "0 seconds"}}, "open", "the machine of the attempt is not lost"},
		{"healthy checking, no job", [][3]string{{"checking", "", "0 seconds"}}, "", "the machine of the attempt is not lost"},
		{"destroyed submitted", [][3]string{{"destroyed", "submitted", "0 seconds"}}, "detached", "the machine of the attempt is not lost"},
		{"no machine", nil, "", "the machine of the attempt is not lost"},
		{"older lost, newest checking", [][3]string{{"failed", "lost", "1 hour"}, {"checking", "", "0 seconds"}}, "open", "the machine of the attempt is not lost"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			egReset(t, l)
			asOwner(t, "DELETE FROM teardown_jobs WHERE resource_id LIKE 'ck-it-%'")
			id := egAttempt(t, l, egSub, egSubV)
			for _, m := range c.machines {
				egMachine(t, l, id, m[0], m[1], m[2])
			}
			switch c.job {
			case "open":
				asOwner(t, "INSERT INTO teardown_jobs (kind, resource_id, attempt_id) VALUES ('disk', 'ck-it-1', '"+id+"')")
			case "detached":
				asOwner(t, "INSERT INTO teardown_jobs (kind, resource_id, attempt_id, detached_at) VALUES ('disk', 'ck-it-1', '"+id+"', now())")
			}
			out, err := egAPI(t, strings.ReplaceAll(toLost, "$ID", id))
			egExpect(t, out, err, c.want)
			if c.want == "" {
				if got := asOwner(t, "SELECT state || '/' || (submitted_at IS NOT NULL) || '/' || (result IS NULL) FROM exam_attempts WHERE id = '"+id+"'"); got != "lost/true/true" {
					t.Fatalf("lost row: %q", got)
				}
			} else if got := egState(t, id); got != "submitted" {
				t.Fatalf("state after refusal: %q", got)
			}
		})
	}
}

// The rewritten submitted_at CHECK: voided and lost allow it set or null, everything before submit still needs null.
func TestExamAttemptsSubmittedAtCheck(t *testing.T) {
	l := guardsFixture(t)
	egReset(t, l)
	for _, c := range []struct{ name, cols, vals string }{
		{"lost with submitted_at", egLost + ", submitted_at", egLostV + ", now()"},
		{"lost without", egLost, egLostV},
		{"voided with submitted_at", "state, voided_at, submitted_at, " + snapCols, "'voided', now(), now(), " + snap},
		{"voided without", "state, voided_at, " + snapCols, "'voided', now(), " + snap},
	} {
		t.Run(c.name, func(t *testing.T) {
			asOwner(t, "DELETE FROM exam_attempts WHERE id = '"+egAttempt(t, l, c.cols, c.vals)+"'")
		})
	}
	rejects(t, "running with submitted_at", attempt(l, egRun+", submitted_at", egRunV+", now()"), "exam_attempts_submitted_at")
	rejects(t, "submitted without", attempt(l, "state, started_at, deadline, "+snapCols, "'submitted', now(), now(), "+snap), "exam_attempts_submitted_at")
	// Voided stays reachable from submitted by the definer function whatever submitted_at holds.
	id := egAttempt(t, l, egSub, egSubV)
	asOwner(t, "SELECT void_attempt('"+id+"', 'checking test', 'submitted')")
	if got := egState(t, id); got != "voided" {
		t.Fatalf("state: %q", got)
	}
}
