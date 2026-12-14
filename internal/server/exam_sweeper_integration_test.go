//go:build integration

package server_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kibanyadev/dojo/internal/server"
	"github.com/kibanyadev/dojo/internal/server/repo"
)

// The exam sweeper (design 3.13, PR 13): every step, its guards and the submit transaction. The sweeper runs in the
// test process under its own application name; the quiet trigger keeps the compose API's out.

type accessRunner struct {
	server.Runner
	mu   sync.Mutex
	log  []string
	fail bool
	// onKeys runs inside SetKeys, before it returns: a hook for what another API instance does during the call.
	onKeys func(keys []string)
}

func (r *accessRunner) add(s string) { r.mu.Lock(); r.log = append(r.log, s); r.mu.Unlock() }
func (r *accessRunner) SetKeys(_ context.Context, id string, keys []string) error {
	if r.fail {
		return errors.New("runner down")
	}
	r.add("keys:" + id + ":" + strings.Join(keys, ","))
	if r.onKeys != nil {
		r.onKeys(keys)
	}
	return nil
}
func (r *accessRunner) Disconnect(_ context.Context, id string) error {
	r.add("disconnect:" + id)
	return nil
}

func sweeperWith(t *testing.T, rn *accessRunner) (*server.ExamSweeper, *repo.Store) {
	t.Helper()
	store, err := repo.Open(context.Background(), apiDBURL(t)+"&application_name=pr13-sweeper")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	return &server.ExamSweeper{Store: store, Access: &server.ExamAccess{Store: store, Runner: rn}}, store
}

func sweep(t *testing.T, s *server.ExamSweeper) server.ExamSweepResult {
	t.Helper()
	res, err := s.Pass(context.Background())
	if err != nil || res.Skipped {
		t.Fatalf("pass: %+v %v", res, err)
	}
	return res
}

// running seeds the attempt as running, started ago seconds back, with deadline left seconds ahead (negative: past).
func running(t *testing.T, attempt string, ago, left int) {
	t.Helper()
	asOwner(t, "UPDATE exam_attempts SET state = 'running', started_at = now() - make_interval(secs => "+itoa(ago)+"), deadline = now() + make_interval(secs => "+itoa(left)+") WHERE id = '"+attempt+"'")
	asOwner(t, "UPDATE machines SET state = 'running' WHERE attempt_id = '"+attempt+"'")
}

func TestSweeperStartsTheClockOfAnUnconnectedMachine(t *testing.T) {
	ada := examUsers(t, "ada")["ada"]
	attempt, machine, _ := readyExam(t, ada, 600)
	s, _ := sweeperWith(t, &accessRunner{})
	if res := sweep(t, s); res.Started != 0 {
		t.Fatalf("started before the wait: %+v", res)
	}
	asOwner(t, "UPDATE machines SET ready_at = now() - interval '1000 seconds' WHERE id = '"+machine+"'")
	if res := sweep(t, s); res.Started != 1 {
		t.Fatalf("not started: %+v", res)
	}
	if got := dbq(t, "SELECT state||'|'||round(extract(epoch FROM now() - started_at))||'|'||extract(epoch FROM deadline - started_at)::int||'|'||extract(epoch FROM (SELECT expires_at FROM machines WHERE id = '"+machine+"') - deadline)::int FROM exam_attempts WHERE id = '"+attempt+"'"); got != "running|100|10800|3600" {
		t.Fatalf("clock: %s", got)
	}
	if res := sweep(t, s); res.Started != 0 {
		t.Fatalf("started twice: %+v", res)
	}
}

func TestSweeperResumesAPauseThatReachedItsLength(t *testing.T) {
	ada := examUsers(t, "ada")["ada"]
	attempt, machine, runner := readyExam(t, ada, 60)
	asOwner(t, "UPDATE exam_attempts SET state = 'paused', started_at = now() - interval '1 hour', deadline = now() + interval '2 hours', paused_at = now() - interval '14 minutes', pause_used = true, access = 'closed' WHERE id = '"+attempt+"'")
	asOwner(t, "UPDATE machines SET state = 'running' WHERE id = '"+machine+"'")
	rn := &accessRunner{}
	s, _ := sweeperWith(t, rn)
	sweep(t, s)
	if got := dbq(t, "SELECT state FROM exam_attempts WHERE id = '"+attempt+"'"); got != "paused" {
		t.Fatalf("resumed early: %s", got)
	}
	if want := "keys:" + runner + ":"; len(rn.log) != 2 || rn.log[0] != want || rn.log[1] != "disconnect:"+runner {
		t.Fatalf("a paused attempt is closed again on every pass: %v", rn.log)
	}
	asOwner(t, "UPDATE exam_attempts SET paused_at = now() - interval '16 minutes' WHERE id = '"+attempt+"'")
	before := dbq(t, "SELECT extract(epoch FROM deadline)::bigint FROM exam_attempts WHERE id = '"+attempt+"'")
	if res := sweep(t, s); res.Resumed != 1 {
		t.Fatalf("not resumed: %+v", res)
	}
	if got := dbq(t, "SELECT state||'|'||(paused_at IS NULL)||'|'||(paused_s BETWEEN 960 AND 962)||'|'||(extract(epoch FROM deadline)::bigint - "+before+" BETWEEN 959 AND 963)||'|'||(abs(extract(epoch FROM (SELECT expires_at FROM machines WHERE id = '"+machine+"') - deadline) - 3600) < 1) FROM exam_attempts WHERE id = '"+attempt+"'"); got != "running|true|true|true|true" {
		t.Fatalf("resume: %s", got)
	}
	// Access is still closed: the next pass writes the key back and records open.
	sweep(t, s)
	if got := dbq(t, "SELECT access FROM exam_attempts WHERE id = '"+attempt+"'"); got != "open" {
		t.Fatalf("access after resume: %s (%v)", got, rn.log)
	}
}

func TestSweeperAccessIsRetriedAfterARunnerFailure(t *testing.T) {
	ada := examUsers(t, "ada")["ada"]
	attempt, _, _ := readyExam(t, ada, 60)
	running(t, attempt, 60, 3600)
	asOwner(t, "UPDATE exam_attempts SET state = 'paused', paused_at = now(), pause_used = true WHERE id = '"+attempt+"'")
	rn := &accessRunner{fail: true}
	s, _ := sweeperWith(t, rn)
	sweep(t, s)
	if got := dbq(t, "SELECT access FROM exam_attempts WHERE id = '"+attempt+"'"); got != "open" {
		t.Fatalf("recorded closed after a failed call: %s", got)
	}
	rn.fail = false
	if res := sweep(t, s); res.Synced != 1 {
		t.Fatalf("synced: %+v", res)
	}
	if got := dbq(t, "SELECT access FROM exam_attempts WHERE id = '"+attempt+"'"); got != "closed" {
		t.Fatalf("access: %s", got)
	}
}

func TestSweeperSubmitsAtTheDeadline(t *testing.T) {
	ada := examUsers(t, "ada")["ada"]
	attempt, machine, _ := readyExam(t, ada, 60)
	running(t, attempt, 3600, 600)
	s, _ := sweeperWith(t, &accessRunner{})
	if res := sweep(t, s); res.Submitted != 0 {
		t.Fatalf("submitted early: %+v", res)
	}
	asOwner(t, "UPDATE exam_attempts SET deadline = now() - interval '1 second' WHERE id = '"+attempt+"'")
	if res := sweep(t, s); res.Submitted != 1 {
		t.Fatalf("not submitted: %+v", res)
	}
	if got := dbq(t, "SELECT state||'|'||submit_reason||'|'||(submitted_at IS NOT NULL)||'|'||(SELECT count(*) FROM exam_defense WHERE attempt_id = a.id)||'|'||(defend_opened_at IS NULL) FROM exam_attempts a WHERE id = '"+attempt+"'"); got != "submitted|deadline|true|0|true" {
		t.Fatalf("attempt: %s", got)
	}
	if got := dbq(t, "SELECT state||'|'||coalesce(end_reason, '-') FROM machines WHERE id = '"+machine+"'"); got != "checking|-" {
		t.Fatalf("machine: %s", got)
	}
	if res := sweep(t, s); res.Submitted != 0 {
		t.Fatalf("submitted twice: %+v", res)
	}
}

func TestSweeperNeverSubmitsAPausedAttempt(t *testing.T) {
	ada := examUsers(t, "ada")["ada"]
	attempt, _, _ := readyExam(t, ada, 60)
	running(t, attempt, 3600, -10)
	asOwner(t, "UPDATE exam_attempts SET state = 'paused', paused_at = now(), pause_used = true, access = 'closed' WHERE id = '"+attempt+"'")
	s, _ := sweeperWith(t, &accessRunner{})
	sweep(t, s)
	if got := dbq(t, "SELECT state FROM exam_attempts WHERE id = '"+attempt+"'"); got != "paused" {
		t.Fatalf("state: %s", got)
	}
}

func TestSubmitExamByTheLearnerAndALostMachine(t *testing.T) {
	us := examUsers(t, "ada", "bob")
	_, store := sweeperWith(t, &accessRunner{})
	ctx := context.Background()
	learner := func(gh string) pgtype.UUID {
		var id pgtype.UUID
		if err := id.Scan(dbq(t, "SELECT id FROM learners WHERE github_id = "+gh)); err != nil {
			t.Fatal(err)
		}
		return id
	}
	asOwner(t, "UPDATE system_flags SET value = '5'::jsonb WHERE key = 'max_exam_machines'")
	adaA, adaM, _ := readyExam(t, us["ada"], 60)
	bobA, bobM, _ := readyExam(t, us["bob"], 60)
	running(t, adaA, 600, 3600)
	running(t, bobA, 600, 3600)

	if err := store.SubmitExam(ctx, learner("1001")); err != nil {
		t.Fatalf("submit: %v", err)
	}
	if got := dbq(t, "SELECT state||'|'||submit_reason||'|'||(SELECT count(*) FROM exam_defense WHERE attempt_id = a.id) FROM exam_attempts a WHERE id = '"+adaA+"'"); got != "submitted|learner|0" {
		t.Fatalf("ada: %s", got)
	}
	if got := dbq(t, "SELECT state||'|'||coalesce(end_reason, '-') FROM machines WHERE id = '"+adaM+"'"); got != "checking|-" {
		t.Fatalf("ada machine: %s", got)
	}
	if err := store.SubmitExam(ctx, learner("1001")); !errors.Is(err, repo.ErrExamNotRunning) {
		t.Fatalf("second submit: %v", err)
	}

	asOwner(t, "UPDATE machines SET state = 'stopping', end_reason = 'lost' WHERE id = '"+bobM+"'")
	if err := store.SubmitExam(ctx, learner("1002")); !errors.Is(err, repo.ErrExamMachineLost) {
		t.Fatalf("lost submit: %v", err)
	}
	if got := dbq(t, "SELECT state||'|'||(lost_at IS NOT NULL)||'|'||access||'|'||(SELECT count(*) FROM exam_defense WHERE attempt_id = a.id)||'|'||(SELECT count(*) FROM inbox_items WHERE ref = a.id||':lost') FROM exam_attempts a WHERE id = '"+bobA+"'"); got != "lost|true|closed|0|1" {
		t.Fatalf("bob: %s", got)
	}
}

// R81: with no diff 2 minutes after submit the sweeper writes the authored three, once, and the 30 minutes run from then.
func TestSweeperWritesTheAuthoredDefendAfterTwoMinutes(t *testing.T) {
	us := examUsers(t, "ada", "bob")
	asOwner(t, "UPDATE system_flags SET value = '5'::jsonb WHERE key = 'max_exam_machines'")
	s, _ := sweeperWith(t, &accessRunner{})
	submitted := func(u labUser, ago string) string {
		a, _, _ := readyExam(t, u, 60)
		asOwner(t, "UPDATE exam_attempts SET state = 'submitted', started_at = now() - interval '4 hours', deadline = now() - interval '1 hour', submitted_at = now() - interval '"+ago+"', submit_reason = 'learner' WHERE id = '"+a+"'")
		asOwner(t, "UPDATE machines SET state = 'stopping', end_reason = 'submitted' WHERE attempt_id = '"+a+"'")
		return a
	}
	young, old := submitted(us["ada"], "90 seconds"), submitted(us["bob"], "3 minutes")
	if res := sweep(t, s); res.DefendOpened != 1 {
		t.Fatalf("first pass: %+v", res)
	}
	if got := dbq(t, "SELECT (defend_opened_at IS NULL)||'|'||coalesce((SELECT string_agg(position||question, ',' ORDER BY position) FROM exam_defense WHERE attempt_id = a.id), '') FROM exam_attempts a WHERE id = '"+young+"'"); got != "true|" {
		t.Fatalf("young attempt: %s", got)
	}
	if got := dbq(t, "SELECT (defend_opened_at IS NOT NULL)||'|'||coalesce((SELECT string_agg(position||question, ',' ORDER BY position) FROM exam_defense WHERE attempt_id = a.id), '') FROM exam_attempts a WHERE id = '"+old+"'"); got != "true|1a,2b,3c" {
		t.Fatalf("old attempt: %s", got)
	}
	if res := sweep(t, s); res.DefendOpened != 0 {
		t.Fatalf("second pass wrote again: %+v", res)
	}
	asOwner(t, "UPDATE exam_attempts SET submitted_at = now() - interval '3 minutes' WHERE id = '"+young+"'")
	if res := sweep(t, s); res.DefendOpened != 1 {
		t.Fatalf("young attempt after 3 minutes: %+v", res)
	}
}

// R81: the window is 30 minutes from the questions, not from submit.
func TestSweeperClosesDefendFromDefendOpenedAt(t *testing.T) {
	us := examUsers(t, "ada", "bob")
	asOwner(t, "UPDATE system_flags SET value = '5'::jsonb WHERE key = 'max_exam_machines'")
	s, _ := sweeperWith(t, &accessRunner{})
	submitted := func(u labUser) string {
		a, _, _ := readyExam(t, u, 60)
		asOwner(t, "UPDATE exam_attempts SET state = 'submitted', started_at = now() - interval '4 hours', deadline = now() - interval '1 hour', submitted_at = now() - interval '40 minutes', submit_reason = 'learner' WHERE id = '"+a+"'")
		asOwner(t, "UPDATE machines SET state = 'stopping', end_reason = 'submitted' WHERE attempt_id = '"+a+"'")
		openDefend(t, a)
		return a
	}
	late, early := submitted(us["ada"]), submitted(us["bob"])
	asOwner(t, "UPDATE exam_attempts SET defend_opened_at = now() - interval '31 minutes' WHERE id = '"+late+"'")
	asOwner(t, "UPDATE exam_attempts SET defend_opened_at = now() - interval '5 minutes' WHERE id = '"+early+"'")
	if res := sweep(t, s); res.Closed != 1 {
		t.Fatalf("pass: %+v", res)
	}
	for id, want := range map[string]string{late: "true", early: "false"} {
		if got := dbq(t, "SELECT (defend_closed_at IS NOT NULL)::text FROM exam_attempts WHERE id = '"+id+"'"); got != want {
			t.Errorf("closed %s = %s, want %s", id, got, want)
		}
	}
}

func TestSweeperClosesDefendAndPublishes(t *testing.T) {
	was := dbq(t, "SELECT value FROM system_flags WHERE key = 'pass_review_required'")
	t.Cleanup(func() {
		asOwner(t, "UPDATE system_flags SET value = '"+was+"'::jsonb WHERE key = 'pass_review_required'")
	})
	us := examUsers(t, "ada", "bob", "cy")
	asOwner(t, "UPDATE system_flags SET value = '5'::jsonb WHERE key = 'max_exam_machines'")
	asOwner(t, "UPDATE system_flags SET value = 'false'::jsonb WHERE key = 'pass_review_required'")
	s, _ := sweeperWith(t, &accessRunner{})

	submitted := func(u labUser, ago, passed int) string {
		a, _, _ := readyExam(t, u, 60)
		asOwner(t, "UPDATE exam_attempts SET state = 'submitted', started_at = now() - interval '4 hours', deadline = now() - interval '1 hour', submitted_at = now() - make_interval(secs => "+itoa(ago)+"), submit_reason = 'learner' WHERE id = '"+a+"'")
		asOwner(t, "UPDATE machines SET state = 'stopping', end_reason = 'submitted' WHERE attempt_id = '"+a+"'")
		asOwner(t, "INSERT INTO exam_item_results (org_id, attempt_id, item_code, passed, learner_summary) SELECT a.org_id, a.id, i->>'code', (n <= "+itoa(passed)+"), 'ok' FROM exam_attempts a, jsonb_array_elements(a.def_snapshot->'items') WITH ORDINALITY AS t(i, n) WHERE a.id = '"+a+"'")
		return a
	}
	passA := submitted(us["ada"], 600, 5)
	notYetA := submitted(us["bob"], 600, 2)
	young := submitted(us["cy"], 60, 5)
	asOwner(t, "UPDATE exam_attempts SET defend_closed_at = now(), provisional_result = '{}'::jsonb WHERE id IN ('"+passA+"', '"+notYetA+"')")
	asOwner(t, "UPDATE exam_attempts SET provisional_result = '{}'::jsonb WHERE id = '"+young+"'")

	if res := sweep(t, s); res.Published != 2 || res.Closed != 0 {
		t.Fatalf("first pass: %+v", res)
	}
	if got := dbq(t, "SELECT state||'|'||result||'|'||items_passed FROM exam_attempts WHERE id = '"+passA+"'"); got != "published|passed|5" {
		t.Fatalf("pass: %s", got)
	}
	if got := dbq(t, "SELECT state||'|'||result||'|'||(retry_after IS NOT NULL) FROM exam_attempts WHERE id = '"+notYetA+"'"); got != "published|not_yet|true" {
		t.Fatalf("not yet: %s", got)
	}
	if got := dbq(t, "SELECT state||'|'||(defend_closed_at IS NULL) FROM exam_attempts WHERE id = '"+young+"'"); got != "submitted|true" {
		t.Fatalf("young: %s", got)
	}

	asOwner(t, "UPDATE exam_attempts SET defend_opened_at = now() - interval '31 minutes' WHERE id = '"+young+"'")
	asOwner(t, "UPDATE system_flags SET value = 'true'::jsonb WHERE key = 'pass_review_required'")
	if res := sweep(t, s); res.Closed != 1 || res.Published != 0 {
		t.Fatalf("second pass: %+v", res)
	}
	if res := sweep(t, s); res.Published != 1 {
		t.Fatalf("third pass: %+v", res)
	}
	if got := dbq(t, "SELECT state||'|'||(defend_closed_at IS NOT NULL)||'|'||coalesce(result, '-') FROM exam_attempts WHERE id = '"+young+"'"); got != "grade_pending|true|-" {
		t.Fatalf("review: %s", got)
	}
}

func TestSweeperMarksALostMachineOnce(t *testing.T) {
	us := examUsers(t, "ada", "bob", "cy")
	asOwner(t, "UPDATE system_flags SET value = '5'::jsonb WHERE key = 'max_exam_machines'")
	s, _ := sweeperWith(t, &accessRunner{})
	runA, runM, _ := readyExam(t, us["ada"], 60)
	pausedA, pausedM, _ := readyExam(t, us["bob"], 60)
	lateA, lateM, _ := readyExam(t, us["cy"], 60)
	running(t, runA, 600, 3600)
	running(t, pausedA, 600, 3600)
	asOwner(t, "UPDATE exam_attempts SET state = 'paused', paused_at = now() - interval '5 minutes', pause_used = true, access = 'closed' WHERE id = '"+pausedA+"'")
	running(t, lateA, 3600, -5)
	asOwner(t, "UPDATE machines SET state = 'stopping', end_reason = 'lost' WHERE id = '"+runM+"'")
	asOwner(t, "UPDATE machines SET state = 'stopping', end_reason = 'expired' WHERE id = '"+pausedM+"'")
	asOwner(t, "UPDATE machines SET state = 'stopping', end_reason = 'lost' WHERE id = '"+lateM+"'")

	if res := sweep(t, s); res.Lost != 2 || res.Submitted != 1 {
		t.Fatalf("pass: %+v", res)
	}
	if got := dbq(t, "SELECT state||'|'||access||'|'||(paused_s BETWEEN 300 AND 302)||'|'||(paused_at IS NULL) FROM exam_attempts WHERE id = '"+pausedA+"'"); got != "lost|closed|true|true" {
		t.Fatalf("paused: %s", got)
	}
	if got := dbq(t, "SELECT state FROM exam_attempts WHERE id = '"+lateA+"'"); got != "submitted" {
		t.Fatalf("a lost machine past the deadline is submitted: %s", got)
	}
	if got := dbq(t, "SELECT count(*)||'|'||min(push_state) FROM inbox_items WHERE kind = 'exam' AND ref LIKE '%:lost'"); got != "2|pending" {
		t.Fatalf("inbox: %s", got)
	}
	// R78: the attempt submitted past its deadline with no machine left and no disk is lost on the next pass.
	if res := sweep(t, s); res.Lost != 1 {
		t.Fatalf("second pass: %+v", res)
	}
	if got := dbq(t, "SELECT state||'|'||(submitted_at IS NOT NULL) FROM exam_attempts WHERE id = '"+lateA+"'"); got != "lost|true" {
		t.Fatalf("late: %s", got)
	}
	if res := sweep(t, s); res.Lost != 0 {
		t.Fatalf("lost twice: %+v", res)
	}
	if got := dbq(t, "SELECT count(*) FROM inbox_items WHERE kind = 'exam' AND ref LIKE '%:lost'"); got != "3" {
		t.Fatalf("inbox after second pass: %s", got)
	}
}

func TestSweeperPassesAreOneAtATime(t *testing.T) {
	examUsers(t, "ada")
	_, store := sweeperWith(t, &accessRunner{})
	conn := apiConn(t)
	ctx := context.Background()
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1, $2)", repo.ExamSweepLockClass, repo.ExamSweepLockKey); err != nil {
		t.Fatal(err)
	}
	if _, locked, err := store.PickExamSweep(ctx, 10); err != nil || locked {
		t.Fatalf("pick while another holds the lock: %v %v", locked, err)
	}
	_ = tx.Rollback(ctx)
	if _, locked, err := store.PickExamSweep(ctx, 10); err != nil || !locked {
		t.Fatalf("pick after release: %v %v", locked, err)
	}
}

func uuidOf(t *testing.T, sql string) pgtype.UUID {
	t.Helper()
	var id pgtype.UUID
	if err := id.Scan(dbq(t, sql)); err != nil {
		t.Fatal(err)
	}
	return id
}

// The pick said paused; auto-resume moved the row to running in the same pass. The access step reads it again, so it
// never sends the close a paused row would get: it opens it.
func TestSweeperResumeThenAccessSendsNoClose(t *testing.T) {
	ada := examUsers(t, "ada")["ada"]
	attempt, machine, runner := readyExam(t, ada, 60)
	asOwner(t, "UPDATE exam_attempts SET state = 'paused', started_at = now() - interval '1 hour', deadline = now() + interval '2 hours', paused_at = now() - interval '16 minutes', pause_used = true, access = 'closed' WHERE id = '"+attempt+"'")
	asOwner(t, "UPDATE machines SET state = 'running' WHERE id = '"+machine+"'")
	rn := &accessRunner{}
	s, _ := sweeperWith(t, rn)
	if res := sweep(t, s); res.Resumed != 1 {
		t.Fatalf("not resumed: %+v", res)
	}
	// The test learner has no key, so the open is `keys:<runner>:` too; what a close adds is the disconnect.
	for _, l := range rn.log {
		if strings.HasPrefix(l, "disconnect:") {
			t.Fatalf("a running attempt was closed: %v", rn.log)
		}
	}
	if len(rn.log) != 1 || !strings.HasPrefix(rn.log[0], "keys:"+runner+":") {
		t.Fatalf("want one open call: %v", rn.log)
	}
	if got := dbq(t, "SELECT state||'|'||access FROM exam_attempts WHERE id = '"+attempt+"'"); got != "running|open" {
		t.Fatalf("after the pass: %s (%v)", got, rn.log)
	}
}

// A close decided while paused is still in flight when the attempt resumes and another instance opens it: the stale
// close must not leave open recorded over an empty key. It leaves access closed, and the next pass writes the key.
func TestSweeperStaleCloseNeverLeavesOpenWithoutAKey(t *testing.T) {
	ada := examUsers(t, "ada")["ada"]
	attempt, machine, _ := readyExam(t, ada, 60)
	asOwner(t, "UPDATE exam_attempts SET state = 'paused', started_at = now() - interval '1 hour', deadline = now() + interval '2 hours', paused_at = now() - interval '1 minute', pause_used = true, access = 'closed' WHERE id = '"+attempt+"'")
	asOwner(t, "UPDATE machines SET state = 'running' WHERE id = '"+machine+"'")
	rn := &accessRunner{}
	once := false
	rn.onKeys = func(keys []string) {
		if len(keys) != 0 || once {
			return
		}
		once = true
		// The learner resumed and another instance recorded open while this call was in flight.
		asOwner(t, "UPDATE exam_attempts SET state = 'running', paused_at = NULL, access = 'open', updated_at = now() WHERE id = '"+attempt+"'")
	}
	s, _ := sweeperWith(t, rn)
	sweep(t, s)
	if got := dbq(t, "SELECT state||'|'||access FROM exam_attempts WHERE id = '"+attempt+"'"); got != "running|closed" {
		t.Fatalf("after the stale close: %s (%v)", got, rn.log)
	}
	sweep(t, s)
	if got := dbq(t, "SELECT state||'|'||access FROM exam_attempts WHERE id = '"+attempt+"'"); got != "running|open" {
		t.Fatalf("after the next pass: %s (%v)", got, rn.log)
	}
}

func TestPublishExamSkipsAnAttemptThatIsNoLongerSubmitted(t *testing.T) {
	ada := examUsers(t, "ada")["ada"]
	attempt, _, _ := readyExam(t, ada, 60)
	running(t, attempt, 60, 3600)
	_, store := sweeperWith(t, &accessRunner{})
	d := repo.ExamDue{Attempt: uuidOf(t, "SELECT '"+attempt+"'::uuid"), Learner: uuidOf(t, "SELECT learner_id FROM exam_attempts WHERE id = '"+attempt+"'")}
	state, err := store.PublishExam(context.Background(), d)
	if err != nil || state != "" {
		t.Fatalf("publish of a running attempt: %q %v", state, err)
	}
	if got := dbq(t, "SELECT state FROM exam_attempts WHERE id = '"+attempt+"'"); got != "running" {
		t.Fatalf("state: %s", got)
	}
}
