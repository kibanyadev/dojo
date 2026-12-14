//go:build integration

package server_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Migration 00047 (design 3.14, R85, R86): exam_appeals, its insert trigger and void_attempt closing an appeal.

// eaNoTrigger and eaTrigger bracket a statement that must bypass the insert trigger: the statements of one -c run in
// one transaction, so a refusal rolls the DISABLE back and a success needs the ENABLE.
const (
	eaNoTrigger = "ALTER TABLE exam_appeals DISABLE TRIGGER exam_appeals_open; "
	eaTrigger   = "; ALTER TABLE exam_appeals ENABLE TRIGGER exam_appeals_open"
)

// eaPublished inserts a published attempt of the learner with the given result and age of publication.
func eaPublished(t *testing.T, l, result, age string) string {
	t.Helper()
	egReset(t, l)
	return egAttempt(t, l, "state, started_at, deadline, submitted_at, defend_closed_at, result, items_passed, published_at, grade_status, "+snapCols,
		"'published', now(), now() + interval '1 hour', now(), now(), '"+result+"', 1, now() - interval '"+age+"', 'published', "+snap)
}

func eaAppeal(id, reason string) string {
	return "INSERT INTO exam_appeals (attempt_id, reason) VALUES ('" + id + "', '" + reason + "')"
}

func TestExamAppealsInsertTrigger(t *testing.T) {
	l := guardsFixture(t)
	id := eaPublished(t, l, "not_yet", "1 day")
	if out, err := egAPI(t, eaAppeal(id, "Part two was marked wrong")); err != nil {
		t.Fatalf("appeal: %v %s", err, out)
	}
	if got := asOwner(t, "SELECT (a.org_id = e.org_id)::text || '/' || a.state || '/' || (a.resolved_at IS NULL)::text || '/' || e.state "+
		"FROM exam_appeals a JOIN exam_attempts e ON e.id = a.attempt_id WHERE e.id = '"+id+"'"); got != "true/open/true/appealed" {
		t.Fatalf("appeal row: %q", got)
	}
	// An attempt that is appealed now cannot be appealed again.
	out, err := egAPI(t, eaAppeal(id, "again"))
	egExpect(t, out, err, "only a published Not yet can be appealed")

	// dojo_api cannot set org_id, state or the decision columns.
	id = eaPublished(t, l, "not_yet", "1 day")
	for _, cols := range []string{"org_id", "state", "resolved_at", "resolved_by", "resolution_note", "id"} {
		out, err = egAPI(t, "INSERT INTO exam_appeals (attempt_id, reason, "+cols+") SELECT '"+id+"', 'r', NULL WHERE false")
		egExpect(t, out, err, "permission denied")
	}
}

func TestExamAppealsInsertRefusals(t *testing.T) {
	l := guardsFixture(t)
	cases := []struct {
		name, result, age, want string
	}{
		{"a pass", "passed", "1 day", "only a published Not yet can be appealed"},
		{"past the window", "not_yet", "8 days", "the appeal window has closed"},
		{"just past the window", "not_yet", "7 days 1 second", "the appeal window has closed"},
		{"inside the window", "not_yet", "6 days 23 hours", ""},
	}
	for _, c := range cases {
		id := eaPublished(t, l, c.result, c.age)
		out, err := egAPI(t, eaAppeal(id, "r"))
		t.Logf("%s", c.name)
		egExpect(t, out, err, c.want)
		wantState := "published"
		if c.want == "" {
			wantState = "appealed"
		}
		if got := egState(t, id); got != wantState {
			t.Fatalf("%s: attempt is %s, want %s", c.name, got, wantState)
		}
	}

	// Not published: submitted, voided, lost.
	for _, v := range []struct{ cols, vals string }{{egSub, egSubV}, {egLost, egLostV}} {
		egReset(t, l)
		id := egAttempt(t, l, v.cols, v.vals)
		out, err := egAPI(t, eaAppeal(id, "r"))
		egExpect(t, out, err, "only a published Not yet can be appealed")
	}
	id := eaPublished(t, l, "not_yet", "1 day")
	asOwner(t, "UPDATE exam_attempts SET state = 'voided', voided_at = now(), result = NULL, items_passed = NULL, retry_after = NULL WHERE id = '"+id+"'")
	out, err := egAPI(t, eaAppeal(id, "r"))
	egExpect(t, out, err, "only a published Not yet can be appealed")

	// An unknown attempt, and a second appeal after the first one was upheld (the attempt is published again).
	out, err = egAPI(t, eaAppeal("00000000-0000-0000-0000-000000000000", "r"))
	egExpect(t, out, err, "no such attempt")
	id = eaPublished(t, l, "not_yet", "1 day")
	if out, err = egAPI(t, eaAppeal(id, "first")); err != nil {
		t.Fatalf("first: %v %s", err, out)
	}
	op := strings.Fields(asOwner(t, "INSERT INTO operators (github_id, github_login) VALUES (910047001, 'appeals-it') ON CONFLICT (github_id) DO UPDATE SET github_login = 'appeals-it' RETURNING id"))[0]
	t.Cleanup(func() {
		asOwner(t, "DELETE FROM exam_appeals WHERE resolved_by = '"+op+"'")
		asOwner(t, "DELETE FROM operators WHERE id = '"+op+"'")
	})
	asOwner(t, "UPDATE exam_appeals SET state = 'upheld', resolved_by = '"+op+"', resolution_note = 'stands', resolved_at = now() WHERE attempt_id = '"+id+"'; "+
		"UPDATE exam_attempts SET state = 'published' WHERE id = '"+id+"'")
	out, err = egAPI(t, eaAppeal(id, "second"))
	egExpect(t, out, err, "exam_appeals_attempt_id_key")
	if got := egState(t, id); got != "published" {
		t.Fatalf("the refused second appeal moved the attempt to %s", got)
	}

	// ON CONFLICT DO NOTHING must not keep the state change of a skipped row, and the refusal is a 23505 on the key.
	out, err = egAPI(t, eaAppeal(id, "third")+" ON CONFLICT (attempt_id) DO NOTHING")
	t.Logf("on conflict: %v %q", err, out)
	if got := egState(t, id); got != "published" {
		t.Fatalf("ON CONFLICT DO NOTHING left the attempt %s", got)
	}
	if got := asOwner(t, "SELECT count(*) FROM exam_appeals WHERE attempt_id = '"+id+"'"); got != "1" {
		t.Fatalf("appeal rows: %q", got)
	}
	out, err = egAPI(t, "DO $$ DECLARE c text; BEGIN "+eaAppeal(id, "fourth")+"; EXCEPTION WHEN unique_violation THEN "+
		"GET STACKED DIAGNOSTICS c = CONSTRAINT_NAME; RAISE EXCEPTION 'code 23505 constraint %', c; END $$")
	egExpect(t, out, err, "code 23505 constraint exam_appeals_attempt_id_key")
}

// No CHECK on exam_attempts forces published_at for a published attempt, so the trigger refuses a missing one.
func TestExamAppealsInsertRefusesNoPublicationTime(t *testing.T) {
	l := guardsFixture(t)
	id := eaPublished(t, l, "not_yet", "1 day")
	asOwner(t, "UPDATE exam_attempts SET published_at = NULL WHERE id = '"+id+"'")
	out, err := egAPI(t, eaAppeal(id, "r"))
	egExpect(t, out, err, "the attempt has no publication time")
	if got := egState(t, id); got != "published" {
		t.Fatalf("attempt: %s", got)
	}
}

func TestExamAppealsChecks(t *testing.T) {
	l := guardsFixture(t)
	op := strings.Fields(asOwner(t, "INSERT INTO operators (github_id, github_login) VALUES (910047002, 'appeals-it2') ON CONFLICT (github_id) DO UPDATE SET github_login = 'appeals-it2' RETURNING id"))[0]
	t.Cleanup(func() {
		asOwner(t, "DELETE FROM exam_appeals WHERE resolved_by = '"+op+"'")
		asOwner(t, "DELETE FROM operators WHERE id = '"+op+"'")
	})
	long := func(n int) string { return strings.Repeat("x", n) }
	cases := []struct{ name, cols, vals, want string }{
		{"empty reason", "reason", "''", "exam_appeals_reason_check"},
		{"leading space", "reason", "' x'", "exam_appeals_reason_check"},
		{"trailing space", "reason", "'x '", "exam_appeals_reason_check"},
		{"1001 characters", "reason", "'" + long(1001) + "'", "exam_appeals_reason_check"},
		{"1000 characters", "reason", "'" + long(1000) + "'", ""},
		{"unknown state", "reason, state, resolved_at", "'r', 'bogus', now()", "exam_appeals_state_check"},
		{"open with a resolved time", "reason, resolved_at", "'r', now()", "exam_appeals_resolved"},
		{"upheld without a time", "reason, state, resolved_by, resolution_note", "'r', 'upheld', '" + op + "', 'n'", "exam_appeals_resolved"},
		{"void without a time", "reason, state", "'r', 'void'", "exam_appeals_resolved"},
		{"upheld without an operator", "reason, state, resolved_at, resolution_note", "'r', 'upheld', now(), 'n'", "exam_appeals_decision"},
		{"upheld without a note", "reason, state, resolved_at, resolved_by", "'r', 'upheld', now(), '" + op + "'", "exam_appeals_decision"},
		{"overturned without a note", "reason, state, resolved_at, resolved_by", "'r', 'overturned', now(), '" + op + "'", "exam_appeals_decision"},
		{"overturned without an operator", "reason, state, resolved_at, resolution_note", "'r', 'overturned', now(), 'n'", "exam_appeals_decision"},
		{"empty note", "reason, state, resolved_at, resolved_by, resolution_note", "'r', 'upheld', now(), '" + op + "', ''", "exam_appeals_resolution_note_check"},
		{"1001 character note", "reason, state, resolved_at, resolved_by, resolution_note", "'r', 'upheld', now(), '" + op + "', '" + long(1001) + "'", "exam_appeals_resolution_note_check"},
		{"upheld", "reason, state, resolved_at, resolved_by, resolution_note", "'r', 'upheld', now(), '" + op + "', '" + long(1000) + "'", ""},
		{"overturned", "reason, state, resolved_at, resolved_by, resolution_note", "'r', 'overturned', now(), '" + op + "', 'n'", ""},
		{"void with no operator or note", "reason, state, resolved_at", "'r', 'void', now()", ""},
	}
	for _, c := range cases {
		id := eaPublished(t, l, "not_yet", "1 day")
		out, err := egOwner(t, eaNoTrigger+"INSERT INTO exam_appeals (org_id, attempt_id, "+c.cols+") SELECT org_id, id, "+c.vals+" FROM exam_attempts WHERE id = '"+id+"'"+eaTrigger)
		t.Logf("%s", c.name)
		egExpect(t, out, err, c.want)
	}

	// One appeal per attempt, and the appeal goes with its attempt.
	id := eaPublished(t, l, "not_yet", "1 day")
	ins := "INSERT INTO exam_appeals (org_id, attempt_id, reason) SELECT org_id, id, 'r' FROM exam_attempts WHERE id = '" + id + "'"
	asOwner(t, eaNoTrigger+ins+eaTrigger)
	out, err := egOwner(t, eaNoTrigger+ins+eaTrigger)
	egExpect(t, out, err, "exam_appeals_attempt_id_key")
	asOwner(t, "DELETE FROM exam_attempts WHERE id = '"+id+"'")
	if got := asOwner(t, "SELECT count(*) FROM exam_appeals WHERE attempt_id = '"+id+"'"); got != "0" {
		t.Fatalf("appeal outlived its attempt: %s", got)
	}
	// The trigger is back on after the DDL above rolled back with its statement.
	if got := asOwner(t, "SELECT tgenabled FROM pg_trigger WHERE tgname = 'exam_appeals_open'"); got != "O" {
		t.Fatalf("trigger state %q", got)
	}
}

func TestVoidClosesAnOpenAppeal(t *testing.T) {
	l := guardsFixture(t)
	t.Cleanup(func() { asOwner(t, "DELETE FROM email_outbox WHERE ref LIKE '%:appeal' AND learner_id = '"+l+"'") })

	// Open appeal: closed as void, with a time, no operator and no note; the unsent corrected E2 goes, the rest stays.
	id := eaPublished(t, l, "not_yet", "1 day")
	if out, err := egAPI(t, eaAppeal(id, "r")); err != nil {
		t.Fatalf("appeal: %v %s", err, out)
	}
	asOwner(t, "INSERT INTO email_outbox (learner_id, to_address, kind, ref) VALUES ('"+l+"', '"+egEmail+"', 'E2', '"+id+":appeal'), "+
		"('"+l+"', '"+egEmail+"', 'E3', '"+id+"'), ('"+l+"', '"+egEmail+"', 'E2', '"+id+":other'), "+
		"('"+l+"', '"+egEmail+"', 'E2', '00000000-0000-0000-0000-00000000aaaa:appeal'), ('"+l+"', '"+egEmail+"', 'E3', '"+id+":appeal')")
	if out, err := egAdmin(t, "SELECT void_attempt('"+id+"', 'r', 'appealed')"); err != nil || out != "t" {
		t.Fatalf("void: %v %q", err, out)
	}
	if got := asOwner(t, "SELECT state || '/' || (resolved_at IS NOT NULL)::text || '/' || (resolved_by IS NULL)::text || '/' || (resolution_note IS NULL)::text FROM exam_appeals WHERE attempt_id = '"+id+"'"); got != "void/true/true/true" {
		t.Fatalf("appeal after the void: %q", got)
	}
	if got := egState(t, id); got != "voided" {
		t.Fatalf("attempt: %s", got)
	}
	if got := asOwner(t, "SELECT string_agg(kind || ' ' || ref, ',' ORDER BY kind, ref) FROM email_outbox WHERE to_address = '"+egEmail+"'"); got !=
		"E2 00000000-0000-0000-0000-00000000aaaa:appeal,E2 "+id+":other,E3 "+id+":appeal" {
		t.Fatalf("outbox after the void: %q", got)
	}

	// A sent corrected E2 stays.
	egReset(t, l)
	id = eaPublished(t, l, "not_yet", "1 day")
	if out, err := egAPI(t, eaAppeal(id, "r")); err != nil {
		t.Fatalf("appeal: %v %s", err, out)
	}
	asOwner(t, "INSERT INTO email_outbox (learner_id, to_address, kind, ref, sent_at) VALUES ('"+l+"', NULL, 'E2', '"+id+":appeal', now())")
	if out, err := egAdmin(t, "SELECT void_attempt('"+id+"', 'r', 'appealed')"); err != nil || out != "t" {
		t.Fatalf("void: %v %q", err, out)
	}
	if got := asOwner(t, "SELECT count(*) FROM email_outbox WHERE ref = '"+id+":appeal' AND sent_at IS NOT NULL"); got != "1" {
		t.Fatalf("sent corrected E2: %q", got)
	}

	// A decided appeal is left as it was.
	egReset(t, l)
	id = eaPublished(t, l, "not_yet", "1 day")
	op := strings.Fields(asOwner(t, "INSERT INTO operators (github_id, github_login) VALUES (910047003, 'appeals-it3') ON CONFLICT (github_id) DO UPDATE SET github_login = 'appeals-it3' RETURNING id"))[0]
	t.Cleanup(func() {
		asOwner(t, "DELETE FROM exam_appeals WHERE resolved_by = '"+op+"'")
		asOwner(t, "DELETE FROM operators WHERE id = '"+op+"'")
	})
	if out, err := egAPI(t, eaAppeal(id, "r")); err != nil {
		t.Fatalf("appeal: %v %s", err, out)
	}
	asOwner(t, "UPDATE exam_appeals SET state = 'upheld', resolved_by = '"+op+"', resolution_note = 'stands', resolved_at = now() WHERE attempt_id = '"+id+"'; "+
		"UPDATE exam_attempts SET state = 'published' WHERE id = '"+id+"'")
	if out, err := egAdmin(t, "SELECT void_attempt('"+id+"', 'r', 'published')"); err != nil || out != "t" {
		t.Fatalf("void: %v %q", err, out)
	}
	if got := asOwner(t, "SELECT state FROM exam_appeals WHERE attempt_id = '"+id+"'"); got != "upheld" {
		t.Fatalf("decided appeal: %q", got)
	}
}

// R86: an overturned attempt is published again as a pass; its unsent corrected E2 goes with a void whatever the state.
func TestVoidDeletesUnsentCorrectedE2OfOverturnedAttempt(t *testing.T) {
	l := guardsFixture(t)
	t.Cleanup(func() { asOwner(t, "DELETE FROM email_outbox WHERE ref LIKE '%:appeal' AND learner_id = '"+l+"'") })
	id := eaPublished(t, l, "not_yet", "1 day")
	if out, err := egAPI(t, eaAppeal(id, "r")); err != nil {
		t.Fatalf("appeal: %v %s", err, out)
	}
	asOwner(t, "UPDATE exam_attempts SET state = 'published', result = 'passed' WHERE id = '"+id+"'")
	asOwner(t, "INSERT INTO email_outbox (learner_id, to_address, kind, ref) VALUES ('"+l+"', '"+egEmail+"', 'E2', '"+id+":appeal')")
	if out, err := egAdmin(t, "SELECT void_attempt('"+id+"', 'r', 'published')"); err != nil || out != "t" {
		t.Fatalf("void: %v %q", err, out)
	}
	if got := asOwner(t, "SELECT count(*) FROM email_outbox WHERE ref = '"+id+":appeal'"); got != "0" {
		t.Fatalf("unsent corrected E2 after the void: %q", got)
	}
}

func TestExamAppealsFunctionPrivileges(t *testing.T) {
	guardsFixture(t)
	if got := asOwner(t, "SELECT has_function_privilege('dojo_api', 'exam_appeals_open()', 'EXECUTE')::text || '/' || has_function_privilege('dojo_admin', 'exam_appeals_open()', 'EXECUTE')::text"); got != "false/false" {
		t.Fatalf("execute on exam_appeals_open: %q", got)
	}
	if got := asOwner(t, "SELECT count(*) FROM pg_proc p WHERE p.proname = 'exam_appeals_open' AND p.prosecdef "+
		"AND p.proconfig = ARRAY['search_path=pg_catalog, public, pg_temp'] AND pg_get_userbyid(p.proowner) = 'dojo'"); got != "1" {
		t.Fatalf("exam_appeals_open definer with a pinned search_path: %q", got)
	}
	_, _ = egOwner(t, "DROP OWNED BY it_public_only")
	_, _ = egOwner(t, "DROP ROLE IF EXISTS it_public_only")
	asOwner(t, "CREATE ROLE it_public_only")
	t.Cleanup(func() { asOwner(t, "DROP OWNED BY it_public_only"); asOwner(t, "DROP ROLE it_public_only") })
	out, err := egOwner(t, "SET ROLE it_public_only; SELECT exam_appeals_open()")
	egExpect(t, out, err, "permission denied for function")
	// void_attempt keeps its grants and its pinned search_path.
	if got := asOwner(t, "SELECT has_function_privilege('dojo_api', 'void_attempt(uuid, text, text)', 'EXECUTE')::text || '/' || has_function_privilege('dojo_admin', 'void_attempt(uuid, text, text)', 'EXECUTE')::text || '/' || has_function_privilege('it_public_only', 'void_attempt(uuid, text, text)', 'EXECUTE')::text"); got != "false/true/false" {
		t.Fatalf("void_attempt grants: %q", got)
	}
}

// R85: the trigger takes the learner before the attempt. A path that locked the attempt first would hold it while it
// waited for the learner, and delete_learner (learner, then attempts) would close a cycle: 40P01.
func TestExamAppealInsertLocksLearnerBeforeAttempt(t *testing.T) {
	l := guardsFixture(t)
	id := eaPublished(t, l, "not_yet", "1 day")
	delErr, workErr := lockOrderRace(t, l, func(ctx context.Context, url string) error {
		conn, err := pgx.Connect(ctx, url)
		if err != nil {
			return err
		}
		defer func() { _ = conn.Close(context.Background()) }()
		_, err = conn.Exec(ctx, "INSERT INTO exam_appeals (attempt_id, reason) VALUES ($1, 'r')", id)
		return err
	})
	noDeadlock(t, "delete_learner", delErr)
	var pgErr *pgconn.PgError
	if !errors.As(workErr, &pgErr) || pgErr.Code != "23503" {
		t.Errorf("appeal insert for a learner deleted first: %v, want 23503 (no such attempt)", workErr)
	}
	if got := asOwner(t, "SELECT count(*) FROM exam_appeals WHERE attempt_id = '"+id+"'"); got != "0" {
		t.Errorf("appeal outlived its learner: %s", got)
	}
}
