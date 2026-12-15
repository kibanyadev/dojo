//go:build integration

package server_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kibanyadev/dojo/internal/server/repo"
)

// Migration 00048 (design 3.14, R84, R85, R86): override_item, admin_publish_attempt and resolve_appeal; 00050 gives
// admin_publish_attempt its operator.

var erOps = 0

// erOperator adds an operator (revoked when asked) and removes it and what it wrote at cleanup.
func erOperator(t *testing.T, revoked bool) string {
	t.Helper()
	erOps++
	gh := fmt.Sprint(910048000 + erOps)
	rev := "NULL"
	if revoked {
		rev = "now()"
	}
	asOwner(t, "DELETE FROM exam_appeals WHERE resolved_by IN (SELECT id FROM operators WHERE github_id = "+gh+")")
	asOwner(t, "UPDATE exam_item_results SET override_passed = NULL, overridden_by = NULL, override_note = NULL WHERE overridden_by IN (SELECT id FROM operators WHERE github_id = "+gh+")")
	asOwner(t, "DELETE FROM operators WHERE github_id = "+gh)
	op := strings.Fields(asOwner(t, "INSERT INTO operators (github_id, github_login, revoked_at) VALUES ("+gh+", 'review-it-"+gh+"', "+rev+") RETURNING id"))[0]
	t.Cleanup(func() {
		asOwner(t, "DELETE FROM exam_appeals WHERE resolved_by = '"+op+"'")
		asOwner(t, "UPDATE exam_item_results SET override_passed = NULL, overridden_by = NULL, override_note = NULL WHERE overridden_by = '"+op+"'")
		asOwner(t, "DELETE FROM operators WHERE id = '"+op+"'")
	})
	return op
}

// erExp reads the expected form an operator would see now: the state and each item's effective result and override.
func erExp(t *testing.T, id string) string {
	t.Helper()
	return asOwner(t, "SELECT jsonb_build_object('state', a.state, 'items', coalesce((SELECT jsonb_object_agg(r.item_code, "+
		"jsonb_build_object('passed', coalesce(r.override_passed, r.passed), 'override', r.override_passed)) "+
		"FROM exam_item_results r WHERE r.attempt_id = a.id), '{}'::jsonb))::text FROM exam_attempts a WHERE a.id = '"+id+"'")
}

// erOK runs expr as dojo_admin and returns its value as text, "<null>" for null.
func erOK(t *testing.T, expr string) string {
	t.Helper()
	out, err := egAdmin(t, "SELECT coalesce(("+expr+")::text, '<null>')")
	if err != nil {
		t.Fatalf("%s: %v %s", expr, err, out)
	}
	return out
}

// erFail runs expr as dojo_admin, wants an error and returns "<sqlstate> <message>".
func erFail(t *testing.T, expr string) string {
	t.Helper()
	out, err := egAdmin(t, "DO $do$ DECLARE c text; m text; BEGIN PERFORM ("+expr+"); "+
		"EXCEPTION WHEN OTHERS THEN GET STACKED DIAGNOSTICS c = RETURNED_SQLSTATE, m = MESSAGE_TEXT; "+
		"RAISE EXCEPTION 'sqlstate=% %', c, m; END $do$")
	if err == nil {
		t.Fatalf("%s: want an error, got %q", expr, out)
	}
	i := strings.Index(out, "sqlstate=")
	if i < 0 {
		t.Fatalf("%s: %q", expr, out)
	}
	return strings.SplitN(out[i+len("sqlstate="):], "\n", 2)[0]
}

func erWant(t *testing.T, name, got, code, msg string) {
	t.Helper()
	if !strings.HasPrefix(got, code+" ") || !strings.Contains(got, msg) {
		t.Fatalf("%s: got %q, want %s %q", name, got, code, msg)
	}
}

// erPending is a scored attempt waiting in grade_pending.
func erPending(t *testing.T, l string, fixes, reply, brief bool) string {
	t.Helper()
	id := egScored(t, l, fixes, reply, brief)
	asOwner(t, "UPDATE exam_attempts SET state = 'grade_pending' WHERE id = '"+id+"'")
	return id
}

// erAppealed is a published Not yet of the learner with its open appeal; it returns the attempt and the appeal.
func erAppealed(t *testing.T, l string, fixes, reply, brief bool) (string, string) {
	t.Helper()
	id := egScored(t, l, fixes, reply, brief)
	if out, err := egPublish(t, id); err != nil || out != "published" {
		t.Fatalf("publish: %v %q", err, out)
	}
	if out, err := egAPI(t, eaAppeal(id, "Part two was marked wrong")); err != nil {
		t.Fatalf("appeal: %v %s", err, out)
	}
	return id, asOwner(t, "SELECT id FROM exam_appeals WHERE attempt_id = '"+id+"'")
}

func erOverride(id, item, passed, note, op, exp string) string {
	return "override_item('" + id + "', '" + item + "', " + passed + ", " + note + ", '" + op + "', '" + exp + "'::jsonb)"
}

func erResolve(appeal, decision, note, op, exp string) string {
	return "resolve_appeal('" + appeal + "', '" + decision + "', " + note + ", '" + op + "', '" + exp + "'::jsonb)"
}

func TestOverrideItem(t *testing.T) {
	l := guardsFixture(t)
	op := erOperator(t, false)
	id := erPending(t, l, true, false, false)

	// The expected form, written out: reply failed and has no override.
	exp := `{"state": "grade_pending", "items": {"fixes": {"passed": true, "override": null}, "reply": {"passed": false, "override": null}, "brief": {"passed": false, "override": null}}}`
	if got := erOK(t, erOverride(id, "reply", "true", "'Read it again'", op, exp)); got != "true" {
		t.Fatalf("override: %q", got)
	}
	if got := asOwner(t, "SELECT passed::text || '/' || override_passed::text || '/' || (overridden_by = '"+op+"')::text || '/' || override_note FROM exam_item_results WHERE attempt_id = '"+id+"' AND item_code = 'reply'"); got != "false/true/true/Read it again" {
		t.Fatalf("item after the override: %q", got)
	}
	// The same call again carries a stale form: the override column changed.
	erWant(t, "repeat", erFail(t, erOverride(id, "reply", "true", "'Read it again'", op, exp)), "40001", "changed")

	// An override that keeps the effective value still changes the form (fixes passed; now overridden to true).
	exp = erExp(t, id)
	if got := erOK(t, erOverride(id, "fixes", "true", "'Checked by hand'", op, exp)); got != "true" {
		t.Fatalf("override same value: %q", got)
	}
	erWant(t, "stale after a same-value override", erFail(t, erOverride(id, "brief", "true", "'n'", op, exp)), "40001", "changed")

	// Clearing: null passed and null note clear all three columns.
	if got := erOK(t, erOverride(id, "reply", "NULL", "NULL", op, erExp(t, id))); got != "true" {
		t.Fatalf("clear: %q", got)
	}
	if got := asOwner(t, "SELECT (override_passed IS NULL AND overridden_by IS NULL AND override_note IS NULL)::text FROM exam_item_results WHERE attempt_id = '"+id+"' AND item_code = 'reply'"); got != "true" {
		t.Fatalf("cleared item: %q", got)
	}

	// The state is part of the form.
	stale := strings.Replace(erExp(t, id), `"grade_pending"`, `"appealed"`, 1)
	erWant(t, "stale state", erFail(t, erOverride(id, "reply", "true", "'n'", op, stale)), "40001", "changed")

	// Not eligible: an unknown attempt or item, an item outside the snapshot, a state other than grade_pending or
	// appealed (with a form that matches it).
	if got := erOK(t, erOverride("00000000-0000-0000-0000-000000000000", "reply", "true", "'n'", op, exp)); got != "false" {
		t.Fatalf("unknown attempt: %q", got)
	}
	if got := erOK(t, erOverride(id, "nope", "true", "'n'", op, erExp(t, id))); got != "false" {
		t.Fatalf("unknown item: %q", got)
	}
	asOwner(t, "INSERT INTO exam_item_results (org_id, attempt_id, item_code, passed, learner_summary) SELECT org_id, id, 'extra', true, 'S' FROM exam_attempts WHERE id = '"+id+"'")
	if got := erOK(t, erOverride(id, "extra", "false", "'n'", op, erExp(t, id))); got != "false" {
		t.Fatalf("item outside the snapshot: %q", got)
	}
	sub := egScored(t, l, true, false, false)
	if got := erOK(t, erOverride(sub, "reply", "true", "'n'", op, erExp(t, sub))); got != "false" {
		t.Fatalf("submitted attempt: %q", got)
	}
	if got := asOwner(t, "SELECT count(*) FROM exam_item_results WHERE attempt_id = '"+sub+"' AND override_passed IS NOT NULL"); got != "0" {
		t.Fatalf("refused override wrote: %q", got)
	}

	// Appealed is eligible.
	ap, _ := erAppealed(t, l, true, false, false)
	if got := erOK(t, erOverride(ap, "reply", "true", "'n'", op, erExp(t, ap))); got != "true" {
		t.Fatalf("appealed: %q", got)
	}
}

func TestOverrideItemParameters(t *testing.T) {
	l := guardsFixture(t)
	op := erOperator(t, false)
	revoked := erOperator(t, true)
	id := erPending(t, l, true, false, false)
	exp := erExp(t, id)
	cases := []struct{ name, passed, note, op, exp, msg string }{
		{"no note", "true", "NULL", op, exp, "an override needs a note of 1 to 1,000 characters"},
		{"blank note", "false", "'   '", op, exp, "an override needs a note of 1 to 1,000 characters"},
		{"1001 characters", "true", "repeat('x', 1001)", op, exp, "an override needs a note of 1 to 1,000 characters"},
		{"note on a clear", "NULL", "'n'", op, exp, "clearing an override takes no note"},
		{"no operator", "true", "'n'", "00000000-0000-0000-0000-000000000000", exp, "unknown or revoked operator"},
		{"revoked operator", "true", "'n'", revoked, exp, "unknown or revoked operator"},
		{"form not an object", "true", "'n'", op, `[]`, "the form the operator saw"},
		{"form without items", "true", "'n'", op, `{"state": "grade_pending"}`, "the form the operator saw"},
		{"form with a number state", "true", "'n'", op, `{"state": 1, "items": {}}`, "the form the operator saw"},
		{"form with an extra key", "true", "'n'", op, `{"state": "grade_pending", "items": {}, "x": 1}`, "the form the operator saw"},
	}
	for _, c := range cases {
		erWant(t, c.name, erFail(t, erOverride(id, "reply", c.passed, c.note, c.op, c.exp)), "22023", c.msg)
	}
	erWant(t, "null form", erFail(t, "override_item('"+id+"', 'reply', true, 'n', '"+op+"', NULL)"), "22023", "the form the operator saw")
	if got := erOK(t, erOverride(id, "reply", "true", "repeat('x', 1000)", op, exp)); got != "true" {
		t.Fatalf("1000 characters: %q", got)
	}
}

func TestAdminPublishAttemptPass(t *testing.T) {
	l := guardsFixture(t)
	op := erOperator(t, false)
	id := erPending(t, l, true, true, false)
	// The flag stays on (seeded true): the operator's publish is the way a pass goes out.
	if got := erOK(t, "admin_publish_attempt('"+id+"', '"+op+"', '"+erExp(t, id)+"'::jsonb)"); got != "passed" {
		t.Fatalf("publish: %q", got)
	}
	if got := asOwner(t, "SELECT state||'/'||result||'/'||items_passed||'/'||grade_status||'/'||(retry_after IS NULL)||'/'||(published_at IS NOT NULL) FROM exam_attempts WHERE id = '"+id+"'"); got != "published/passed/2/published/true/true" {
		t.Fatalf("attempt: %q", got)
	}
	if got := asOwner(t, "SELECT count(*) FROM role_passes WHERE attempt_id = '"+id+"' AND learner_id = '"+l+"'"); got != "1" {
		t.Fatalf("role pass: %q", got)
	}
	if got := asOwner(t, "SELECT string_agg(kind || ' ' || ref, ',') FROM email_outbox WHERE to_address = '"+egEmail+"'"); got != "E2 "+id {
		t.Fatalf("outbox: %q", got)
	}
	if got := asOwner(t, "SELECT ref||'/'||title||'/'||body||'/'||url FROM inbox_items WHERE learner_id = '"+l+"'"); got != id+"/You passed T/2 of 3 items held, 2 were needed.//record" {
		t.Fatalf("inbox: %q", got)
	}
	// A repeat with the form it was sent with is stale now.
	erWant(t, "repeat", erFail(t, "admin_publish_attempt('"+id+"', '"+op+"', '"+strings.Replace(erExp(t, id), `"published"`, `"grade_pending"`, 1)+"'::jsonb)"), "40001", "changed")
	// With the published form it is not eligible.
	if got := erOK(t, "admin_publish_attempt('"+id+"', '"+op+"', '"+erExp(t, id)+"'::jsonb)"); got != "<null>" {
		t.Fatalf("published again: %q", got)
	}

	// The flag off changes nothing for the operator's publish.
	asOwner(t, "UPDATE system_flags SET value = 'false'::jsonb WHERE key = 'pass_review_required'")
	id = erPending(t, l, true, true, true)
	if got := erOK(t, "admin_publish_attempt('"+id+"', '"+op+"', '"+erExp(t, id)+"'::jsonb)"); got != "passed" {
		t.Fatalf("publish with the flag off: %q", got)
	}
}

// An override turns a waiting pass into a Not yet: E3 and a retry date.
func TestAdminPublishAttemptNotYet(t *testing.T) {
	l := guardsFixture(t)
	op := erOperator(t, false)
	id := erPending(t, l, true, true, false)
	if got := erOK(t, erOverride(id, "reply", "false", "'The reply misses the cause'", op, erExp(t, id))); got != "true" {
		t.Fatalf("override: %q", got)
	}
	if got := erOK(t, "admin_publish_attempt('"+id+"', '"+op+"', '"+erExp(t, id)+"'::jsonb)"); got != "not_yet" {
		t.Fatalf("publish: %q", got)
	}
	if got := asOwner(t, "SELECT state||'/'||result||'/'||items_passed||'/'||(retry_after = published_at + interval '7 days') FROM exam_attempts WHERE id = '"+id+"'"); got != "published/not_yet/1/true" {
		t.Fatalf("attempt: %q", got)
	}
	if got := asOwner(t, "SELECT count(*) FROM role_passes WHERE attempt_id = '"+id+"'"); got != "0" {
		t.Fatalf("role pass: %q", got)
	}
	if got := asOwner(t, "SELECT string_agg(kind || ' ' || ref, ',') FROM email_outbox WHERE to_address = '"+egEmail+"'"); got != "E3 "+id {
		t.Fatalf("outbox: %q", got)
	}
	egNotYetBody(t, l, id, "UTC")
}

// Issue #476: a revoked, unknown or null operator is refused and nothing is written.
func TestAdminPublishAttemptRefusesRevokedOperator(t *testing.T) {
	l := guardsFixture(t)
	id := erPending(t, l, true, true, false)
	exp := erExp(t, id)
	revoked := erOperator(t, true)
	for name, op := range map[string]string{"revoked": "'" + revoked + "'", "unknown": "gen_random_uuid()", "null": "NULL"} {
		erWant(t, name, erFail(t, "admin_publish_attempt('"+id+"', "+op+", '"+exp+"'::jsonb)"), "22023", "unknown or revoked operator")
	}
	if got := egState(t, id); got != "grade_pending" {
		t.Fatalf("state after refusals: %q", got)
	}
	if got := asOwner(t, "SELECT count(*) FROM role_passes WHERE attempt_id = '"+id+"'"); got != "0" {
		t.Fatalf("role pass: %q", got)
	}
}

func TestAdminPublishAttemptRefusals(t *testing.T) {
	l := guardsFixture(t)
	op := erOperator(t, false)
	if got := erOK(t, "admin_publish_attempt('00000000-0000-0000-0000-000000000000', '"+op+"', "+`'{"state": "grade_pending", "items": {}}'::jsonb)`); got != "<null>" {
		t.Fatalf("unknown attempt: %q", got)
	}
	// Submitted, with a form that matches it: not eligible.
	id := egScored(t, l, true, true, false)
	if got := erOK(t, "admin_publish_attempt('"+id+"', '"+op+"', '"+erExp(t, id)+"'::jsonb)"); got != "<null>" {
		t.Fatalf("submitted: %q", got)
	}
	// Stale state.
	id = erPending(t, l, true, true, false)
	stale := strings.Replace(erExp(t, id), `"grade_pending"`, `"submitted"`, 1)
	erWant(t, "stale", erFail(t, "admin_publish_attempt('"+id+"', '"+op+"', '"+stale+"'::jsonb)"), "40001", "changed")
	erWant(t, "null form", erFail(t, "admin_publish_attempt('"+id+"', '"+op+"', NULL)"), "22023", "the form the operator saw")
	// A missing item row and a defend that is not closed are refused as publish_attempt refuses them.
	asOwner(t, "DELETE FROM exam_item_results WHERE attempt_id = '"+id+"' AND item_code = 'brief'")
	erWant(t, "missing row", erFail(t, "admin_publish_attempt('"+id+"', '"+op+"', '"+erExp(t, id)+"'::jsonb)"), "23514", "does not have a result for every item")
	id = erPending(t, l, true, true, false)
	asOwner(t, "UPDATE exam_attempts SET defend_closed_at = NULL WHERE id = '"+id+"'")
	erWant(t, "defend open", erFail(t, "admin_publish_attempt('"+id+"', '"+op+"', '"+erExp(t, id)+"'::jsonb)"), "23514", "defend is not closed")
	if got := egState(t, id); got != "grade_pending" {
		t.Fatalf("state after refusals: %q", got)
	}
	if got := asOwner(t, "SELECT count(*) FROM email_outbox WHERE to_address = '"+egEmail+"'"); got != "0" {
		t.Fatalf("mail after refusals: %q", got)
	}
}

func TestResolveAppealUpheld(t *testing.T) {
	l := guardsFixture(t)
	op := erOperator(t, false)
	id, appeal := erAppealed(t, l, true, false, false)
	before := asOwner(t, "SELECT published_at::text || '/' || retry_after::text FROM exam_attempts WHERE id = '"+id+"'")
	// An override during the appeal changes the count, not the result.
	if got := erOK(t, erOverride(id, "fixes", "false", "'The queue still refuses jobs'", op, erExp(t, id))); got != "true" {
		t.Fatalf("override: %q", got)
	}
	if got := erOK(t, erResolve(appeal, "upheld", "'We checked both parts again.'", op, erExp(t, id))); got != `{"result": "not_yet", "voided": []}` {
		t.Fatalf("resolve: %q", got)
	}
	if got := asOwner(t, "SELECT state||'/'||result||'/'||items_passed||'/'||published_at::text||'/'||retry_after::text FROM exam_attempts WHERE id = '"+id+"'"); got != "published/not_yet/0/"+before {
		t.Fatalf("attempt: %q", got)
	}
	if got := asOwner(t, "SELECT state||'/'||(resolved_by = '"+op+"')::text||'/'||resolution_note||'/'||(resolved_at IS NOT NULL)::text FROM exam_appeals WHERE id = '"+appeal+"'"); got != "upheld/true/We checked both parts again./true" {
		t.Fatalf("appeal: %q", got)
	}
	if got := asOwner(t, "SELECT kind||'/'||title||'/'||body||'/'||url FROM inbox_items WHERE learner_id = '"+l+"' AND ref = '"+id+":appeal'"); got != "exam/T: appeal reviewed/We reviewed your appeal. The result stands.//exam/et-role" {
		t.Fatalf("inbox: %q", got)
	}
	// No mail for an upheld appeal (R88): only the original E3.
	if got := asOwner(t, "SELECT string_agg(kind || ' ' || ref, ',') FROM email_outbox WHERE to_address = '"+egEmail+"'"); got != "E3 "+id {
		t.Fatalf("outbox: %q", got)
	}
	if got := asOwner(t, "SELECT count(*) FROM role_passes WHERE learner_id = '"+l+"'"); got != "0" {
		t.Fatalf("role pass: %q", got)
	}
	// A repeat is stale (the attempt is published now); with the new form it is not eligible.
	erWant(t, "repeat", erFail(t, erResolve(appeal, "upheld", "'again'", op, strings.Replace(erExp(t, id), `"published"`, `"appealed"`, 1))), "40001", "changed")
	if got := erOK(t, erResolve(appeal, "upheld", "'again'", op, erExp(t, id))); got != "<null>" {
		t.Fatalf("decided appeal: %q", got)
	}
}

func TestResolveAppealOverturned(t *testing.T) {
	l := guardsFixture(t)
	op := erOperator(t, false)
	t.Cleanup(func() { asOwner(t, "DELETE FROM email_outbox WHERE learner_id = '"+l+"' AND ref LIKE '%:appeal'") })

	cases := []struct{ name, later, machine string }{
		{"later preflight", "preflight", ""},
		{"later running with its machine", "running", "running"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// An earlier attempt, the appealed one, then later ones: published pass, appealed Not yet, the open one,
			// voided and lost ones that stay, and one of another role.
			id, appeal := erAppealed(t, l, true, false, false)
			earlier := egAttempt(t, l, egPub, egPubV)
			pass := egAttempt(t, l, egPub, strings.Replace(egPubV, "'not_yet', 1", "'passed', 2", 1))
			asOwner(t, "INSERT INTO role_passes (org_id, learner_id, role_id, attempt_id, exam_result) SELECT org_id, learner_id, role_id, id, 'passed' FROM exam_attempts WHERE id = '"+pass+"'")
			asOwner(t, "INSERT INTO email_outbox (learner_id, to_address, kind, ref) VALUES ('"+l+"', '"+egEmail+"', 'E2', '"+pass+"')")
			appealedLater := egAttempt(t, l, egPub, strings.Replace(egPubV, "'published'", "'appealed'", 1))
			asOwner(t, eaNoTrigger+"INSERT INTO exam_appeals (org_id, attempt_id, reason) SELECT org_id, id, 'later' FROM exam_attempts WHERE id = '"+appealedLater+"'"+eaTrigger)
			voided := egAttempt(t, l, "state, voided_at", "'voided', now()")
			lost := egAttempt(t, l, egLost, egLostV)
			open := map[string]func() string{
				"preflight": func() string { return egAttempt(t, l, "", "") },
				"running":   func() string { return egAttempt(t, l, egRun, egRunV) },
			}[c.later]()
			if c.machine != "" {
				egMachine(t, l, open, c.machine, "", "0 seconds")
			}
			other := strings.Fields(asOwner(t, "INSERT INTO exam_attempts (org_id, learner_id, role_id, state, started_at, deadline, submitted_at, defend_closed_at, result, items_passed, published_at, grade_status, variant_id, def_snapshot) "+
				"SELECT l.org_id, l.id, r.id, 'published', now(), now(), now(), now(), 'not_yet', 1, now(), 'published', 'et-other/day-01', '{}'::jsonb FROM learners l, roles r WHERE l.id = '"+l+"' AND r.slug = 'et-other' RETURNING id"))[0]
			// Created order: earlier, the appealed one, then the rest in insert order.
			for i, a := range []string{earlier, id, pass, appealedLater, voided, lost, open, other} {
				asOwner(t, fmt.Sprintf("UPDATE exam_attempts SET created_at = now() - interval '1 day' + interval '%d minutes' WHERE id = '%s'", i, a))
			}

			if got := erOK(t, erOverride(id, "reply", "true", "'The reply names the cause'", op, erExp(t, id))); got != "true" {
				t.Fatalf("override: %q", got)
			}
			want := []string{pass, appealedLater, open}
			got := erOK(t, erResolve(appeal, "overturned", "'Part two holds.'", op, erExp(t, id)))
			wantJSON := asOwner(t, "SELECT jsonb_build_object('result', 'passed', 'voided', (SELECT jsonb_agg(x ORDER BY x) FROM unnest(ARRAY['"+strings.Join(want, "','")+"']::uuid[]) x))::text")
			if got != wantJSON {
				t.Fatalf("resolve: %q, want %q", got, wantJSON)
			}

			if got := asOwner(t, "SELECT state||'/'||result||'/'||items_passed||'/'||(retry_after IS NULL)::text FROM exam_attempts WHERE id = '"+id+"'"); got != "published/passed/2/true" {
				t.Fatalf("attempt: %q", got)
			}
			if got := asOwner(t, "SELECT string_agg(attempt_id::text, ',') FROM role_passes WHERE learner_id = '"+l+"'"); got != id {
				t.Fatalf("role passes: %q, want only %s", got, id)
			}
			if got := asOwner(t, "SELECT state||'/'||(resolved_by = '"+op+"')::text||'/'||resolution_note FROM exam_appeals WHERE id = '"+appeal+"'"); got != "overturned/true/Part two holds." {
				t.Fatalf("appeal: %q", got)
			}
			for _, v := range want {
				if got := egState(t, v); got != "voided" {
					t.Fatalf("later attempt %s: %s", v, got)
				}
				if got := asOwner(t, "SELECT count(*) FROM inbox_items WHERE ref = '"+v+":void'"); got != "1" {
					t.Fatalf("void inbox of %s: %s", v, got)
				}
			}
			for v, st := range map[string]string{earlier: "published", voided: "voided", lost: "lost", other: "published"} {
				if got := egState(t, v); got != st {
					t.Fatalf("untouched attempt %s: %s, want %s", v, got, st)
				}
			}
			if got := asOwner(t, "SELECT state FROM exam_appeals WHERE attempt_id = '"+appealedLater+"'"); got != "void" {
				t.Fatalf("later appeal: %q", got)
			}
			if c.machine != "" {
				if got := asOwner(t, "SELECT state||'/'||end_reason FROM machines WHERE attempt_id = '"+open+"'"); got != "stopping/voided" {
					t.Fatalf("machine: %q", got)
				}
			}
			// The appealed attempt's unsent E3 and the later pass's unsent E2 are gone; the corrected E2 is queued.
			if got := asOwner(t, "SELECT string_agg(kind || ' ' || ref, ',' ORDER BY kind, ref) FROM email_outbox WHERE to_address = '"+egEmail+"'"); got != "E2 "+id+":appeal" {
				t.Fatalf("outbox: %q", got)
			}
			if got := asOwner(t, "SELECT title||'/'||body||'/'||url FROM inbox_items WHERE learner_id = '"+l+"' AND ref = '"+id+":appeal'"); got != "You passed T/Changed after your appeal. 2 of 3 items held, 2 were needed.//record" {
				t.Fatalf("inbox: %q", got)
			}
		})
	}
}

// The corrected E2 follows the role_passed email preference and the learner's address; a sent E3 stays.
func TestResolveAppealOverturnedMailRules(t *testing.T) {
	l := guardsFixture(t)
	op := erOperator(t, false)
	t.Cleanup(func() { asOwner(t, "DELETE FROM email_outbox WHERE learner_id = '"+l+"' AND ref LIKE '%:appeal'") })

	id, appeal := erAppealed(t, l, true, false, false)
	asOwner(t, "DELETE FROM email_outbox WHERE ref = '"+id+"'")
	asOwner(t, "INSERT INTO email_outbox (learner_id, to_address, kind, ref, sent_at) VALUES ('"+l+"', NULL, 'E3', '"+id+"', now())")
	asOwner(t, "INSERT INTO notification_prefs (org_id, learner_id, kind, push, email) SELECT org_id, id, 'role_passed', false, false FROM learners WHERE id = '"+l+"'")
	erOK(t, erOverride(id, "reply", "true", "'n'", op, erExp(t, id)))
	if got := erOK(t, erResolve(appeal, "overturned", "'n'", op, erExp(t, id))); got != `{"result": "passed", "voided": []}` {
		t.Fatalf("resolve: %q", got)
	}
	if got := asOwner(t, "SELECT string_agg(kind || '/' || (sent_at IS NOT NULL)::text, ',') FROM email_outbox WHERE ref LIKE '"+id+"%'"); got != "E3/true" {
		t.Fatalf("outbox with the email off: %q", got)
	}
	if got := asOwner(t, "SELECT push_state FROM inbox_items WHERE ref = '"+id+":appeal'"); got != "none" {
		t.Fatalf("push with the pref off: %q", got)
	}

	asOwner(t, "DELETE FROM notification_prefs WHERE learner_id = '"+l+"'")
	id, appeal = erAppealed(t, l, true, false, false)
	erOK(t, erOverride(id, "reply", "true", "'n'", op, erExp(t, id)))
	asOwner(t, "UPDATE learners SET email = NULL WHERE id = '"+l+"'")
	if got := erOK(t, erResolve(appeal, "overturned", "'n'", op, erExp(t, id))); got != `{"result": "passed", "voided": []}` {
		t.Fatalf("resolve: %q", got)
	}
	if got := asOwner(t, "SELECT count(*) FROM email_outbox WHERE ref = '"+id+":appeal'"); got != "0" {
		t.Fatalf("corrected E2 with no address: %q", got)
	}
}

func TestResolveAppealRefusals(t *testing.T) {
	l := guardsFixture(t)
	op := erOperator(t, false)
	revoked := erOperator(t, true)
	id, appeal := erAppealed(t, l, true, false, false)
	exp := erExp(t, id)

	for _, c := range []struct{ name, decision, note, op, exp, msg string }{
		{"bad decision", "void", "'n'", op, exp, "a decision is upheld or overturned"},
		{"no note", "upheld", "NULL", op, exp, "a decision needs a note of 1 to 1,000 characters"},
		{"blank note", "upheld", "' '", op, exp, "a decision needs a note of 1 to 1,000 characters"},
		{"1001 characters", "upheld", "repeat('x', 1001)", op, exp, "a decision needs a note of 1 to 1,000 characters"},
		{"revoked operator", "upheld", "'n'", revoked, exp, "unknown or revoked operator"},
		{"unknown operator", "upheld", "'n'", "00000000-0000-0000-0000-000000000000", exp, "unknown or revoked operator"},
		{"bad form", "upheld", "'n'", op, `{"state": "appealed"}`, "the form the operator saw"},
	} {
		erWant(t, c.name, erFail(t, erResolve(appeal, c.decision, c.note, c.op, c.exp)), "22023", c.msg)
	}
	if got := erOK(t, erResolve("00000000-0000-0000-0000-000000000000", "upheld", "'n'", op, exp)); got != "<null>" {
		t.Fatalf("unknown appeal: %q", got)
	}
	// The decision must match the effective items: 1 of 3 cannot be overturned, 2 of 3 cannot be upheld.
	erWant(t, "overturn a Not yet", erFail(t, erResolve(appeal, "overturned", "'n'", op, exp)), "23514", "the overrides do not support this decision")
	if got := erOK(t, erOverride(id, "brief", "true", "'n'", op, exp)); got != "true" {
		t.Fatalf("override: %q", got)
	}
	erWant(t, "stale form after an override", erFail(t, erResolve(appeal, "upheld", "'n'", op, exp)), "40001", "changed")
	exp = erExp(t, id)
	erWant(t, "uphold a pass", erFail(t, erResolve(appeal, "upheld", "'n'", op, exp)), "23514", "the overrides do not support this decision")
	if got := asOwner(t, "SELECT a.state || '/' || e.state FROM exam_appeals a JOIN exam_attempts e ON e.id = a.attempt_id WHERE a.id = '"+appeal+"'"); got != "open/appealed" {
		t.Fatalf("after refusals: %q", got)
	}

	// A voided attempt's appeal is void: not eligible with the form that matches it.
	if out, err := egAdmin(t, "SELECT void_attempt('"+id+"', 'r', 'appealed')"); err != nil || out != "t" {
		t.Fatalf("void: %v %q", err, out)
	}
	if got := erOK(t, erResolve(appeal, "upheld", "'n'", op, erExp(t, id))); got != "<null>" {
		t.Fatalf("void appeal: %q", got)
	}
}

// R84: dojo_admin only, definers with a pinned search_path, nothing for PUBLIC or dojo_api.
func TestExamReviewFunctionsPrivileges(t *testing.T) {
	guardsFixture(t)
	fns := []string{
		"override_item(uuid, text, boolean, text, uuid, jsonb)",
		"admin_publish_attempt(uuid, uuid, jsonb)",
		"resolve_appeal(uuid, text, text, uuid, jsonb)",
	}
	for _, f := range fns {
		if got := asOwner(t, "SELECT has_function_privilege('dojo_api', '"+f+"', 'EXECUTE')::text || '/' || has_function_privilege('dojo_admin', '"+f+"', 'EXECUTE')::text"); got != "false/true" {
			t.Fatalf("%s grants: %q", f, got)
		}
		if got := asOwner(t, "SELECT count(*) FROM pg_proc p WHERE p.oid = '"+f+"'::regprocedure AND p.prosecdef "+
			"AND p.proconfig = ARRAY['search_path=pg_catalog, public, pg_temp'] AND pg_get_userbyid(p.proowner) = 'dojo'"); got != "1" {
			t.Fatalf("%s definer with a pinned search_path: %q", f, got)
		}
	}
	if got := asOwner(t, "SELECT (to_regprocedure('admin_publish_attempt(uuid,jsonb)') IS NULL)::text"); got != "true" {
		t.Fatalf("the two-argument admin_publish_attempt must be gone: %q", got)
	}
	// The two helpers run inside the definers only.
	for _, f := range []string{"exam_review_form(uuid)", "exam_review_form_valid(jsonb)"} {
		if got := asOwner(t, "SELECT has_function_privilege('dojo_api', '"+f+"', 'EXECUTE')::text || '/' || has_function_privilege('dojo_admin', '"+f+"', 'EXECUTE')::text"); got != "false/false" {
			t.Fatalf("%s grants: %q", f, got)
		}
	}
	_, _ = egOwner(t, "DROP OWNED BY it_public_only")
	_, _ = egOwner(t, "DROP ROLE IF EXISTS it_public_only")
	asOwner(t, "CREATE ROLE it_public_only")
	t.Cleanup(func() { asOwner(t, "DROP OWNED BY it_public_only"); asOwner(t, "DROP ROLE it_public_only") })
	for _, sql := range []string{
		"SELECT exam_review_form(gen_random_uuid())",
		"SELECT exam_review_form_valid('{}')",
		"SELECT override_item(gen_random_uuid(), 'reply', true, 'n', gen_random_uuid(), '{}')",
		"SELECT admin_publish_attempt(gen_random_uuid(), gen_random_uuid(), '{}')",
		"SELECT resolve_appeal(gen_random_uuid(), 'upheld', 'n', gen_random_uuid(), '{}')",
	} {
		out, err := egOwner(t, "SET ROLE it_public_only; "+sql)
		egExpect(t, out, err, "permission denied for function")
		out, err = egAPI(t, sql)
		egExpect(t, out, err, "permission denied for function")
	}
}

// erAdminRace runs sql as dojo_admin while a delete_learner transaction holds the learner (lockOrderRace).
func erAdminRace(t *testing.T, l, sql string, args ...any) (delErr, workErr error) {
	t.Helper()
	pw := envExample(t, "DOJO_ADMIN_DB_PASSWORD")
	return lockOrderRace(t, l, func(ctx context.Context, url string) error {
		cfg, err := pgx.ParseConfig(url)
		if err != nil {
			return err
		}
		cfg.User, cfg.Password = "dojo_admin", pw
		conn, err := pgx.ConnectConfig(ctx, cfg)
		if err != nil {
			return err
		}
		defer func() { _ = conn.Close(context.Background()) }()
		_, err = conn.Exec(ctx, sql, args...)
		return err
	})
}

func erNoDeadlock(t *testing.T, delErr, workErr error, l string) {
	t.Helper()
	noDeadlock(t, "delete_learner", delErr)
	var pgErr *pgconn.PgError
	if errors.As(workErr, &pgErr) && pgErr.Code == "40P01" {
		t.Errorf("function: deadlock: %v", workErr)
	} else if workErr != nil {
		t.Errorf("function: %v", workErr)
	}
	if got := asOwner(t, "SELECT count(*) FROM learners WHERE id = '"+l+"'"); got != "0" {
		t.Errorf("learner outlived the delete: %s", got)
	}
}

// 3.13: each function takes the learner before the attempt. Taking the attempt first would hold it while waiting for
// the learner, and delete_learner (learner, then attempts) would close a cycle: 40P01.
func TestOverrideItemLocksLearnerBeforeAttempt(t *testing.T) {
	l := guardsFixture(t)
	op := erOperator(t, false)
	id := erPending(t, l, true, false, false)
	exp := erExp(t, id)
	delErr, workErr := erAdminRace(t, l, "SELECT override_item($1, 'reply', true, 'n', $2, $3::jsonb)", id, op, exp)
	erNoDeadlock(t, delErr, workErr, l)
}

func TestAdminPublishAttemptLocksLearnerBeforeAttempt(t *testing.T) {
	l := guardsFixture(t)
	op := erOperator(t, false)
	id := erPending(t, l, true, true, false)
	exp := erExp(t, id)
	delErr, workErr := erAdminRace(t, l, "SELECT admin_publish_attempt($1, $2, $3::jsonb)", id, op, exp)
	erNoDeadlock(t, delErr, workErr, l)
	if got := asOwner(t, "SELECT count(*) FROM role_passes WHERE attempt_id = '"+id+"'"); got != "0" {
		t.Errorf("a pass outlived its learner: %s", got)
	}
}

func TestResolveAppealLocksLearnerBeforeAttempt(t *testing.T) {
	l := guardsFixture(t)
	op := erOperator(t, false)
	id, appeal := erAppealed(t, l, true, false, false)
	erOK(t, erOverride(id, "reply", "true", "'n'", op, erExp(t, id)))
	egAttempt(t, l, egRun, egRunV)
	exp := erExp(t, id)
	delErr, workErr := erAdminRace(t, l, "SELECT resolve_appeal($1, 'overturned', 'n', $2, $3::jsonb)", appeal, op, exp)
	erNoDeadlock(t, delErr, workErr, l)
}

// erConn opens a connection as role user with an application name the probes can find.
func erConn(ctx context.Context, t *testing.T, user, pw, app string) *pgx.Conn {
	t.Helper()
	cfg, err := pgx.ParseConfig(apiDBURL(t))
	if err != nil {
		t.Fatal(err)
	}
	cfg.User, cfg.Password = user, pw
	cfg.RuntimeParams["application_name"] = app
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	return conn
}

// erWaitBlocked waits until a backend of app waits on a lock.
func erWaitBlocked(ctx context.Context, t *testing.T, probe *pgx.Conn, app string) {
	t.Helper()
	for blocked := false; !blocked; {
		if ctx.Err() != nil {
			t.Fatalf("%s never blocked on a lock", app)
		}
		if err := probe.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE application_name = $1 AND wait_event_type = 'Lock')", app).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A revoke committed after the call took its locks is seen: the operator row is locked FOR SHARE, so a revoke that
// is still open makes the call wait, and the call then refuses the revoked operator.
func TestOperatorRevokeRacesTheReviewFunctions(t *testing.T) {
	l := guardsFixture(t)
	pw := envExample(t, "DOJO_ADMIN_DB_PASSWORD")
	for _, name := range []string{"override_item", "admin_publish_attempt", "resolve_appeal"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			op := erOperator(t, false)
			var sql string
			var args []any
			if name == "override_item" {
				id := erPending(t, l, true, false, false)
				sql, args = "SELECT override_item($1, 'reply', true, 'n', $2, $3::jsonb)", []any{id, op, erExp(t, id)}
			} else if name == "admin_publish_attempt" {
				id := erPending(t, l, true, true, false)
				sql, args = "SELECT admin_publish_attempt($1, $2, $3::jsonb)", []any{id, op, erExp(t, id)}
			} else {
				id, appeal := erAppealed(t, l, true, false, false)
				sql, args = "SELECT resolve_appeal($1, 'upheld', 'n', $2, $3::jsonb)", []any{appeal, op, erExp(t, id)}
			}
			owner := erConn(ctx, t, "dojo", envExample(t, "POSTGRES_PASSWORD"), "pr16b-revoke")
			probe := erConn(ctx, t, "dojo", envExample(t, "POSTGRES_PASSWORD"), "pr16b-probe")
			tx, err := owner.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(context.Background()) }()
			if _, err := tx.Exec(ctx, "UPDATE operators SET revoked_at = now() WHERE id = $1", op); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				conn := erConn(ctx, t, "dojo_admin", pw, "pr16b-call")
				_, err := conn.Exec(ctx, sql, args...)
				done <- err
			}()
			erWaitBlocked(ctx, t, probe, "pr16b-call")
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			var pgErr *pgconn.PgError
			if err := <-done; !errors.As(err, &pgErr) || pgErr.Code != "22023" || !strings.Contains(pgErr.Message, "revoked operator") {
				t.Fatalf("a call that raced a revoke: %v, want 22023 revoked operator", err)
			}
		})
	}
}

// resolve_appeal takes the learner FOR UPDATE before it reads the later attempts, as Start does (LockLearnerForExam).
// The overturn is parked on a later attempt's row, so it holds the learner and the attempt but has written nothing
// (a child row it inserted would take the learner FOR KEY SHARE and hold a Start off by itself). A Start of the same
// learner and role must wait, and then see the role pass and refuse, so the learner never holds a pass and a new
// attempt. Without the learner lock Start runs through the gap and commits an attempt the overturn never sees.
func TestResolveAppealOverturnHoldsOffStart(t *testing.T) {
	l := guardsFixture(t)
	op := erOperator(t, false)
	t.Cleanup(func() { asOwner(t, "DELETE FROM email_outbox WHERE learner_id = '"+l+"' AND ref LIKE '%:appeal'") })
	id, appeal := erAppealed(t, l, true, false, false)
	later := egAttempt(t, l, egPub, egPubV)
	asOwner(t, "UPDATE exam_attempts SET created_at = now() - interval '1 day' WHERE id = '"+id+"'")
	erOK(t, erOverride(id, "reply", "true", "'The reply names the cause'", op, erExp(t, id)))
	// The retry wait is over, so Start would admit the learner but for the pass the overturn writes.
	asOwner(t, "UPDATE exam_attempts SET retry_after = now() - interval '1 day' WHERE id = '"+id+"'")
	exp := erExp(t, id)
	orgID, roleID := asOwner(t, "SELECT org_id FROM exam_attempts WHERE id = '"+id+"'"), asOwner(t, "SELECT role_id FROM exam_attempts WHERE id = '"+id+"'")
	pg := func(s string) pgtype.UUID {
		u, err := uuid.Parse(s)
		if err != nil {
			t.Fatal(err)
		}
		return pgtype.UUID{Bytes: u, Valid: true}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	probe := erConn(ctx, t, "dojo", envExample(t, "POSTGRES_PASSWORD"), "pr16b-probe")
	blocker := erConn(ctx, t, "dojo", envExample(t, "POSTGRES_PASSWORD"), "pr16b-blocker")
	btx, err := blocker.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = btx.Rollback(context.Background()) }()
	if _, err := btx.Exec(ctx, "SELECT 1 FROM exam_attempts WHERE id = $1 FOR UPDATE", later); err != nil {
		t.Fatal(err)
	}

	resolved := make(chan error, 1)
	go func() {
		conn := erConn(ctx, t, "dojo_admin", envExample(t, "DOJO_ADMIN_DB_PASSWORD"), "pr16b-resolve")
		_, err := conn.Exec(ctx, "SELECT resolve_appeal($1, 'overturned', 'Part two holds.', $2, $3::jsonb)", appeal, op, exp)
		resolved <- err
	}()
	erWaitBlocked(ctx, t, probe, "pr16b-resolve")

	// Start's own steps (StartExamPreflight): the learner first, then the role pass, then the insert.
	started := make(chan string, 1)
	go func() {
		conn := erConn(ctx, t, "dojo_api", envExample(t, "DOJO_API_DB_PASSWORD"), "pr16b-start")
		stx, err := conn.Begin(ctx)
		if err != nil {
			started <- "begin: " + err.Error()
			return
		}
		defer func() { _ = stx.Rollback(context.Background()) }()
		q := repo.New(stx)
		if _, err := q.LockLearnerForExam(ctx, pg(l)); err != nil {
			started <- "lock: " + err.Error()
			return
		}
		passed, err := q.HasRolePass(ctx, repo.HasRolePassParams{LearnerID: pg(l), RoleID: pg(roleID)})
		if err != nil {
			started <- "pass: " + err.Error()
			return
		}
		if passed {
			started <- "refused"
			return
		}
		if _, err := q.InsertExamAttempt(ctx, repo.InsertExamAttemptParams{OrgID: pg(orgID), LearnerID: pg(l), RoleID: pg(roleID)}); err != nil {
			started <- "insert: " + err.Error()
			return
		}
		if err := stx.Commit(ctx); err != nil {
			started <- "commit: " + err.Error()
			return
		}
		started <- "started"
	}()
	var early string
	select {
	case early = <-started:
	case <-time.After(2 * time.Second):
	}
	if early != "" {
		t.Errorf("Start went ahead of an overturn that holds the learner: %s", early)
	}
	if err := btx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-resolved; err != nil {
		t.Fatalf("resolve: %v", err)
	}
	got := early
	if got == "" {
		got = <-started
	}
	if got != "refused" {
		t.Errorf("Start after the overturn: %q, want refused", got)
	}
	if got := asOwner(t, "SELECT count(*) FROM exam_attempts WHERE learner_id = '"+l+"' AND state NOT IN ('voided', 'lost', 'published', 'appealed')"); got != "0" {
		t.Errorf("%s attempts left open next to the pass", got)
	}
	if got := asOwner(t, "SELECT count(*) FROM role_passes WHERE learner_id = '"+l+"'"); got != "1" {
		t.Errorf("role passes: %s", got)
	}
}

// A later attempt created in the same instant as the appealed one is ordered by id: the greater id is voided, the
// smaller one is an earlier attempt and stays.
func TestResolveAppealOverturnTieBreaksByID(t *testing.T) {
	l := guardsFixture(t)
	op := erOperator(t, false)
	t.Cleanup(func() { asOwner(t, "DELETE FROM email_outbox WHERE learner_id = '"+l+"' AND ref LIKE '%:appeal'") })
	id, appeal := erAppealed(t, l, true, false, false)
	const smaller, greater = "00000000-0000-0000-0000-000000000001", "ffffffff-ffff-ffff-ffff-fffffffffffe"
	egAttempt(t, l, "id, "+egPub, "'"+smaller+"', "+egPubV)
	egAttempt(t, l, "id, "+egPub, "'"+greater+"', "+egPubV)
	asOwner(t, "UPDATE exam_attempts SET created_at = now() - interval '1 day' WHERE learner_id = '"+l+"'")
	erOK(t, erOverride(id, "reply", "true", "'The reply names the cause'", op, erExp(t, id)))

	want := asOwner(t, "SELECT jsonb_build_object('result', 'passed', 'voided', jsonb_build_array('"+greater+"'))::text")
	if got := erOK(t, erResolve(appeal, "overturned", "'Part two holds.'", op, erExp(t, id))); got != want {
		t.Fatalf("resolve: %q, want %q", got, want)
	}
	if got := egState(t, greater); got != "voided" {
		t.Errorf("the attempt with the greater id: %s, want voided", got)
	}
	if got := egState(t, smaller); got != "published" {
		t.Errorf("the attempt with the smaller id: %s, want published", got)
	}
}
