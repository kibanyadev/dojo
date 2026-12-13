package repo

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

// ExamSweepLockClass and ExamSweepLockKey are the exam sweeper's advisory lock, (7, 0) (R58).
const (
	ExamSweepLockClass = 7
	ExamSweepLockKey   = 0
)

var (
	// ErrExamNotRunning is a submit of an attempt that is not running (or, for the deadline, not yet past it).
	ErrExamNotRunning = errors.New("exam is not running")
	// ErrExamMachineLost is a submit that found the machine lost (R68): the attempt is now lost.
	ErrExamMachineLost = errors.New("exam machine is lost")
)

// examUnconnectedWait is how long a ready machine waits for a first connection before the sweeper starts the clock (R54).
const examUnconnectedWait = 15 * time.Minute

type actorKey struct{}

// AsExamSweeper marks ctx so every transaction begun through it sets dojo.actor to exam_sweeper: a test trigger keeps the
// compose API's sweeper off rows a test moves by hand, as it does for the machine pool.
func AsExamSweeper(ctx context.Context) context.Context {
	return context.WithValue(ctx, actorKey{}, true)
}

func (s *Store) beginExamTx(ctx context.Context) (pgx.Tx, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin: %w", err)
	}
	if ctx.Value(actorKey{}) != nil {
		if _, err := tx.Exec(ctx, `SELECT set_config('dojo.actor', 'exam_sweeper', true)`); err != nil {
			_ = tx.Rollback(context.WithoutCancel(ctx))
			return nil, fmt.Errorf("mark actor: %w", err)
		}
	}
	return tx, nil
}

// lockExamAttempt takes the learner (KEY SHARE) and then the attempt (FOR UPDATE), the lock order of every exam
// transaction. It reports false for a learner or an attempt that is gone.
func lockExamAttempt(ctx context.Context, tx pgx.Tx, learner, attempt pgtype.UUID) (state string, ok bool, err error) {
	var one int
	switch err := tx.QueryRow(ctx, `SELECT 1 FROM learners WHERE id = $1 FOR KEY SHARE`, learner).Scan(&one); {
	case errors.Is(err, pgx.ErrNoRows):
		return "", false, nil
	case err != nil:
		return "", false, fmt.Errorf("lock learner: %w", err)
	}
	switch err := tx.QueryRow(ctx, `SELECT state FROM exam_attempts WHERE id = $1 AND learner_id = $2 FOR UPDATE`, attempt, learner).Scan(&state); {
	case errors.Is(err, pgx.ErrNoRows):
		return "", false, nil
	case err != nil:
		return "", false, fmt.Errorf("lock attempt: %w", err)
	}
	return state, true, nil
}

// lockLearnersShared takes the given learners FOR KEY SHARE in id order, the first lock of a batch that then locks
// attempts, and returns the ones that still exist.
func lockLearnersShared(ctx context.Context, tx pgx.Tx, ids []pgtype.UUID) ([]pgtype.UUID, error) {
	rows, err := tx.Query(ctx, `SELECT id FROM learners WHERE id = ANY($1::uuid[]) ORDER BY id FOR KEY SHARE`, ids)
	if err != nil {
		return nil, fmt.Errorf("lock learners: %w", err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[pgtype.UUID])
	if err != nil {
		return nil, fmt.Errorf("lock learners: %w", err)
	}
	return out, nil
}

// ExamDue is one attempt a sweep step found due. ReadyAt is set for a clock start; RunnerID, State and Access for the
// access step.
type ExamDue struct {
	Attempt, Learner pgtype.UUID
	ReadyAt          time.Time
	RunnerID         string
	State, Access    string
}

// ExamSweepWork is what one pass found due, by step (3.13).
type ExamSweepWork struct {
	Start, Resume, Access, Deadline, Defend, Publish, Lost []ExamDue
}

// newestMachineLost is R68's test on the attempt a: its newest machine ended as lost or expired.
const newestMachineLost = `EXISTS (SELECT 1 FROM (SELECT state, end_reason FROM machines WHERE attempt_id = a.id
    ORDER BY created_at DESC, id DESC LIMIT 1) m WHERE m.state IN ('stopping', 'failed', 'destroyed') AND m.end_reason IN ('lost', 'expired'))`

// diskNotDetached is R78's other half for a submitted attempt a: no teardown row has its disk detached.
const diskNotDetached = `NOT EXISTS (SELECT 1 FROM teardown_jobs tj WHERE tj.attempt_id = a.id AND tj.detached_at IS NOT NULL)`

const (
	dueStartSQL = `SELECT a.id, a.learner_id, m.ready_at FROM exam_attempts a
JOIN machines m ON m.attempt_id = a.id AND m.kind = 'exam' AND m.state = 'ready'
WHERE a.state = 'preparing' AND m.ready_at <= clock_timestamp() - interval '15 minutes'
ORDER BY m.ready_at, a.id LIMIT $1`
	dueResumeSQL = `SELECT id, learner_id FROM exam_attempts a
WHERE state = 'paused' AND paused_at + make_interval(secs => (def_snapshot->>'pause_s')::int) <= clock_timestamp()
ORDER BY paused_at, id LIMIT $1`
	dueAccessSQL = `SELECT a.id, a.learner_id, a.state, a.access, m.runner_id::text FROM exam_attempts a
JOIN LATERAL (SELECT state, runner_id FROM machines WHERE attempt_id = a.id AND kind = 'exam' ORDER BY created_at DESC, id DESC LIMIT 1) m
  ON m.state IN ('ready', 'running') AND m.runner_id IS NOT NULL
WHERE a.state = 'paused' OR (a.state = 'running' AND a.access = 'closed')
ORDER BY random() LIMIT $1`
	dueDeadlineSQL = `SELECT id, learner_id FROM exam_attempts WHERE state = 'running' AND deadline <= clock_timestamp() ORDER BY deadline, id LIMIT $1`
	dueDefendSQL   = `SELECT id, learner_id FROM exam_attempts
WHERE state = 'submitted' AND defend_closed_at IS NULL AND submitted_at + interval '30 minutes' <= clock_timestamp()
ORDER BY submitted_at, id LIMIT $1`
	duePublishSQL = `SELECT id, learner_id FROM exam_attempts
WHERE state = 'submitted' AND provisional_result IS NOT NULL AND defend_closed_at IS NOT NULL ORDER BY submitted_at, id LIMIT $1`
	dueLostSQL = `SELECT id, learner_id FROM exam_attempts a
WHERE (a.state = 'paused' OR (a.state = 'running' AND a.deadline > clock_timestamp()) OR (a.state = 'submitted' AND ` + diskNotDetached + `))
  AND ` + newestMachineLost + ` ORDER BY a.id LIMIT $1`
)

// PickExamSweep reads, under pg_try_advisory_xact_lock(7, 0), what is due in each step of the sweeper and releases the
// lock (R58): the caller's runner calls and writes run outside it, each guarded on the state it read. It reports false,
// with nothing read, when another task holds the lock.
func (s *Store) PickExamSweep(ctx context.Context, limit int) (ExamSweepWork, bool, error) {
	var w ExamSweepWork
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return w, false, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	var locked bool
	if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1, $2)`, ExamSweepLockClass, ExamSweepLockKey).Scan(&locked); err != nil {
		return w, false, fmt.Errorf("advisory lock (%d, %d): %w", ExamSweepLockClass, ExamSweepLockKey, err)
	}
	if !locked {
		return w, false, nil
	}
	steps := []struct {
		sql  string
		into *[]ExamDue
		scan func(pgx.Rows, *ExamDue) error
	}{
		{dueStartSQL, &w.Start, func(r pgx.Rows, d *ExamDue) error { return r.Scan(&d.Attempt, &d.Learner, &d.ReadyAt) }},
		{dueResumeSQL, &w.Resume, scanIDs},
		{dueAccessSQL, &w.Access, func(r pgx.Rows, d *ExamDue) error {
			return r.Scan(&d.Attempt, &d.Learner, &d.State, &d.Access, &d.RunnerID)
		}},
		{dueDeadlineSQL, &w.Deadline, scanIDs},
		{dueDefendSQL, &w.Defend, scanIDs},
		{duePublishSQL, &w.Publish, scanIDs},
		{dueLostSQL, &w.Lost, scanIDs},
	}
	for _, st := range steps {
		rows, err := tx.Query(ctx, st.sql, limit)
		if err != nil {
			return ExamSweepWork{}, false, fmt.Errorf("read due: %w", err)
		}
		for rows.Next() {
			var d ExamDue
			if err := st.scan(rows, &d); err != nil {
				rows.Close()
				return ExamSweepWork{}, false, fmt.Errorf("read due: %w", err)
			}
			*st.into = append(*st.into, d)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return ExamSweepWork{}, false, fmt.Errorf("read due: %w", err)
		}
	}
	return w, true, nil
}

func scanIDs(r pgx.Rows, d *ExamDue) error { return r.Scan(&d.Attempt, &d.Learner) }

// StartExamClockDue starts the clock of an attempt whose machine has waited ready for 15 minutes (R54), at ready_at plus
// the wait, so the learner's time never counts from when the sweeper got to it. It reports false when the guard no
// longer held (the learner connected, or the attempt left preparing).
func (s *Store) StartExamClockDue(ctx context.Context, d ExamDue) (bool, error) {
	tx, err := s.beginExamTx(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	state, ok, err := lockExamAttempt(ctx, tx, d.Learner, d.Attempt)
	if err != nil || !ok || state != "preparing" {
		return false, err
	}
	var readyAt time.Time
	err = tx.QueryRow(ctx, `SELECT ready_at FROM machines WHERE attempt_id = $1 AND kind = 'exam' AND state = 'ready'
AND ready_at <= clock_timestamp() - interval '15 minutes' ORDER BY created_at DESC, id DESC LIMIT 1`, d.Attempt).Scan(&readyAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read ready machine: %w", err)
	}
	moved, err := startExamClock(ctx, tx, d.Attempt, readyAt.Add(examUnconnectedWait))
	if err != nil || !moved {
		return false, err
	}
	return true, commitExam(ctx, tx)
}

func commitExam(ctx context.Context, tx pgx.Tx) error {
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// resumeExam moves a paused attempt back to running inside tx, which holds its row lock: the deadline moves by the time
// actually paused, which is added to paused_s (R56). due restricts it to a pause that reached pause_s (the sweeper); the
// learner's resume passes false. It reports false when the attempt was not paused (or not due). The machine's expiry
// follows the deadline. Access goes back to closed whatever it said: a close that failed halfway (keys cleared, the
// disconnect failed) left it open, and only a closed access gets the key written back.
func resumeExam(ctx context.Context, tx pgx.Tx, attempt pgtype.UUID, due bool) (bool, error) {
	var learner pgtype.UUID
	err := tx.QueryRow(ctx, `WITH d AS (SELECT id, round(extract(epoch FROM clock_timestamp() - paused_at))::int AS s FROM exam_attempts
  WHERE id = $1 AND state = 'paused'
    AND (NOT $2::boolean OR paused_at + make_interval(secs => (def_snapshot->>'pause_s')::int) <= clock_timestamp()))
UPDATE exam_attempts a SET state = 'running', deadline = a.deadline + make_interval(secs => d.s), paused_s = a.paused_s + d.s,
    paused_at = NULL, access = 'closed', updated_at = now()
FROM d WHERE a.id = d.id RETURNING a.learner_id`, attempt, due).Scan(&learner)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("resume: %w", err)
	}
	if err := moveExamExpiry(ctx, tx, attempt); err != nil {
		return false, err
	}
	if err := notifyExam(ctx, tx, learner, attempt, "running"); err != nil {
		return false, err
	}
	return true, nil
}

// ResumeExamDue is auto-resume (step 2): a pause that lasted pause_s ends by itself.
func (s *Store) ResumeExamDue(ctx context.Context, d ExamDue) (bool, error) {
	tx, err := s.beginExamTx(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if _, ok, err := lockExamAttempt(ctx, tx, d.Learner, d.Attempt); err != nil || !ok {
		return false, err
	}
	moved, err := resumeExam(ctx, tx, d.Attempt, true)
	if err != nil || !moved {
		return false, err
	}
	return true, commitExam(ctx, tx)
}

// ExamAccessView is what the access sync decides on, read under the learner and attempt locks (R56): the state and
// access now, the runner of the newest live exam machine (empty when there is none) and the row's updated_at, which
// RecordExamAccess checks so a change made while the runner was called is never overwritten.
type ExamAccessView struct {
	Attempt, Learner pgtype.UUID
	State, Access    string
	RunnerID         string
	Version          time.Time
}

// ExamAccessView re-reads the attempt in a short transaction, learner then attempt, released before any runner call. It
// reports false for an attempt that is gone.
func (s *Store) ExamAccessView(ctx context.Context, learner, attempt pgtype.UUID) (ExamAccessView, bool, error) {
	v := ExamAccessView{Attempt: attempt, Learner: learner}
	tx, err := s.beginExamTx(ctx)
	if err != nil {
		return v, false, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if _, ok, err := lockExamAttempt(ctx, tx, learner, attempt); err != nil || !ok {
		return v, false, err
	}
	err = tx.QueryRow(ctx, `SELECT a.state, a.access, a.updated_at, coalesce((SELECT CASE WHEN m.state IN ('ready', 'running') THEN coalesce(m.runner_id::text, '') ELSE '' END
  FROM machines m WHERE m.attempt_id = a.id AND m.kind = 'exam' ORDER BY m.created_at DESC, m.id DESC LIMIT 1), '')
FROM exam_attempts a WHERE a.id = $1`, attempt).Scan(&v.State, &v.Access, &v.Version, &v.RunnerID)
	if err != nil {
		return v, false, fmt.Errorf("read access: %w", err)
	}
	return v, true, nil
}

// RecordExamAccess records what the runner was told for the attempt (R56), guarded on the state and version of v, the
// view the call was decided on. When the attempt changed meanwhile nothing is recorded as sent; a close that finds the
// attempt running again instead leaves access closed and bumps the version, so the next pass opens it again and an open
// that raced this close cannot record over it. It reports false when it recorded nothing as sent.
func (s *Store) RecordExamAccess(ctx context.Context, v ExamAccessView, sent string) (bool, error) {
	tx, err := s.beginExamTx(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	state, ok, err := lockExamAttempt(ctx, tx, v.Learner, v.Attempt)
	if err != nil || !ok {
		return false, err
	}
	tag, err := tx.Exec(ctx, `UPDATE exam_attempts SET access = $2, updated_at = clock_timestamp()
WHERE id = $1 AND access <> $2 AND state = $3 AND updated_at = $4`, v.Attempt, sent, v.State, v.Version)
	if err != nil {
		return false, fmt.Errorf("record access: %w", err)
	}
	recorded := tag.RowsAffected() == 1
	if !recorded && sent == "closed" && state == "running" && v.State != "running" {
		if _, err := tx.Exec(ctx, `UPDATE exam_attempts SET access = 'closed', updated_at = clock_timestamp() WHERE id = $1 AND state = 'running'`, v.Attempt); err != nil {
			return false, fmt.Errorf("repair access: %w", err)
		}
		return false, s.commitNotify(ctx, tx, v, "running")
	}
	if !recorded {
		return false, nil
	}
	return true, s.commitNotify(ctx, tx, v, state)
}

func (s *Store) commitNotify(ctx context.Context, tx pgx.Tx, v ExamAccessView, state string) error {
	if err := notifyExam(ctx, tx, v.Learner, v.Attempt, state); err != nil {
		return err
	}
	return commitExam(ctx, tx)
}

// SubmitExamDue is step 4: a running attempt past its deadline is submitted with reason deadline, through the same
// transaction as the learner's submit. It reports false when the attempt was no longer due.
func (s *Store) SubmitExamDue(ctx context.Context, d ExamDue) (bool, error) {
	tx, err := s.beginExamTx(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	state, ok, err := lockExamAttempt(ctx, tx, d.Learner, d.Attempt)
	if err != nil || !ok {
		return false, err
	}
	switch _, err := submitExam(ctx, tx, d.Attempt, state, "deadline"); {
	case errors.Is(err, ErrExamNotRunning):
		return false, nil
	case err != nil:
		return false, err
	}
	return true, commitExam(ctx, tx)
}

// lockOpenExam takes the learner (KEY SHARE) and then the learner's open attempt (FOR UPDATE), the lock order of every
// exam transaction. found is false when the learner has no open attempt.
func lockOpenExam(ctx context.Context, tx pgx.Tx, learner pgtype.UUID) (attempt pgtype.UUID, state string, found bool, err error) {
	var one int
	switch err := tx.QueryRow(ctx, `SELECT 1 FROM learners WHERE id = $1 FOR KEY SHARE`, learner).Scan(&one); {
	case errors.Is(err, pgx.ErrNoRows):
		return attempt, "", false, ErrLearnerGone
	case err != nil:
		return attempt, "", false, fmt.Errorf("lock learner: %w", err)
	}
	switch err := tx.QueryRow(ctx, `SELECT id, state FROM exam_attempts
WHERE learner_id = $1 AND state IN ('preflight', 'preparing', 'running', 'paused', 'submitted', 'grade_pending') FOR UPDATE`, learner).Scan(&attempt, &state); {
	case errors.Is(err, pgx.ErrNoRows):
		return attempt, "", false, nil
	case err != nil:
		return attempt, "", false, fmt.Errorf("lock attempt: %w", err)
	}
	return attempt, state, true, nil
}

// SubmitExam is the learner's submit (the route of PR 14 calls it): the open attempt of the learner, which must be
// running. When its machine is lost the attempt moves to lost instead, that move is committed, and the answer is
// ErrExamMachineLost (R68).
func (s *Store) SubmitExam(ctx context.Context, learner pgtype.UUID) error {
	tx, err := s.beginExamTx(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	attempt, state, found, err := lockOpenExam(ctx, tx, learner)
	if err != nil {
		return err
	}
	if !found {
		return ErrExamNotRunning
	}
	lost, err := submitExam(ctx, tx, attempt, state, "learner")
	if err != nil {
		return err
	}
	if err := commitExam(ctx, tx); err != nil {
		return err
	}
	if lost {
		return ErrExamMachineLost
	}
	return nil
}

// submitExam is the submit transaction body, shared by the learner's route and the sweeper's deadline step; tx holds the
// learner and attempt locks and state is what the attempt row said. A deadline submit needs the deadline reached. A
// learner's submit before the deadline of an attempt whose machine is lost moves it to lost instead (lost true): its
// answers were never final. Otherwise the attempt moves to submitted, the three defend rows are written from the
// snapshot, and the machine, if live, goes to checking with its teardown_jobs row, which closes its session (R71).
func submitExam(ctx context.Context, tx pgx.Tx, attempt pgtype.UUID, state, reason string) (lost bool, err error) {
	if state != "running" {
		return false, ErrExamNotRunning
	}
	var learner pgtype.UUID
	var pastDeadline, machineLost bool
	err = tx.QueryRow(ctx, `SELECT a.learner_id, a.deadline <= clock_timestamp(), `+newestMachineLost+` FROM exam_attempts a WHERE a.id = $1`, attempt).Scan(&learner, &pastDeadline, &machineLost)
	if err != nil {
		return false, fmt.Errorf("read attempt: %w", err)
	}
	if reason == "deadline" && !pastDeadline {
		return false, ErrExamNotRunning
	}
	if reason == "learner" && !pastDeadline && machineLost {
		// The deadline can pass between the read above and the trigger's own clock: then the attempt is submitted as
		// the deadline's, in the same transaction, instead of failing the learner's submit.
		sp, err := tx.Begin(ctx)
		if err != nil {
			return false, fmt.Errorf("savepoint: %w", err)
		}
		switch err := loseExam(ctx, sp, attempt, learner); {
		case err == nil:
			return true, sp.Commit(ctx)
		case isPastDeadline(err):
			if rerr := sp.Rollback(ctx); rerr != nil {
				return false, fmt.Errorf("rollback savepoint: %w", rerr)
			}
			reason = "deadline"
		default:
			_ = sp.Rollback(context.WithoutCancel(ctx))
			return false, err
		}
	}
	if _, err := tx.Exec(ctx, `INSERT INTO exam_defense (org_id, attempt_id, position, question)
SELECT a.org_id, a.id, n, coalesce(nullif(left(a.def_snapshot->'variant'->'defend'->>(n - 1), 300), ''), 'Describe what you did and why.')
FROM exam_attempts a, generate_series(1, 3) n WHERE a.id = $1 ON CONFLICT (attempt_id, position) DO NOTHING`, attempt); err != nil {
		return false, fmt.Errorf("write defend: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE exam_attempts SET state = 'submitted', submitted_at = clock_timestamp(), submit_reason = $2, updated_at = now()
WHERE id = $1 AND state = 'running'`, attempt, reason); err != nil {
		return false, fmt.Errorf("submit: %w", err)
	}
	// R71: the disk's teardown row is written before the machine moves, so no detach can ever precede it.
	if _, err := tx.Exec(ctx, `INSERT INTO teardown_jobs (kind, resource_id, attempt_id)
SELECT 'disk', runner_id::text, attempt_id FROM machines
WHERE attempt_id = $1 AND kind = 'exam' AND state IN ('ready', 'running', 'paused') AND runner_id IS NOT NULL
ON CONFLICT DO NOTHING`, attempt); err != nil {
		return false, fmt.Errorf("teardown row: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE machines SET state = 'checking', lease_until = NULL, updated_at = now()
WHERE attempt_id = $1 AND kind = 'exam' AND state IN ('ready', 'running', 'paused') AND runner_id IS NOT NULL`, attempt); err != nil {
		return false, fmt.Errorf("check machine: %w", err)
	}
	return false, notifyExam(ctx, tx, learner, attempt, "submitted")
}

// isPastDeadline is the 00039 trigger's refusal of a lost move on a running attempt whose deadline has passed.
func isPastDeadline(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "23514" && strings.Contains(pe.Message, "past its deadline")
}

// loseExam moves a running, paused or submitted attempt to lost (R68, R78) inside tx: lost_at, access closed, the time paused added to
// paused_s, and one exam inbox item (push by the exam pref, no email). The guard trigger checks the machine itself.
func loseExam(ctx context.Context, tx pgx.Tx, attempt, learner pgtype.UUID) error {
	var org pgtype.UUID
	var slug string
	err := tx.QueryRow(ctx, `WITH d AS (SELECT id, CASE WHEN state <> 'paused' OR paused_at IS NULL THEN 0 ELSE round(extract(epoch FROM clock_timestamp() - paused_at))::int END AS s
  FROM exam_attempts WHERE id = $1 AND state IN ('running', 'paused', 'submitted'))
UPDATE exam_attempts a SET state = 'lost', lost_at = clock_timestamp(), access = 'closed', paused_s = a.paused_s + d.s, paused_at = NULL, updated_at = now()
FROM d WHERE a.id = d.id RETURNING a.org_id, (SELECT slug FROM roles WHERE id = a.role_id)`, attempt).Scan(&org, &slug)
	if err != nil {
		return fmt.Errorf("lose attempt: %w", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO inbox_items (org_id, learner_id, kind, ref, title, body, url, push_state, push_next_at)
SELECT $1, $2, 'exam', $3::text || ':lost', 'Your exam machine stopped working',
       'This attempt does not count. You can start again now. Your answers are kept with the attempt.', '/exam/' || $4::text,
       CASE WHEN p.push THEN 'pending' ELSE 'none' END, CASE WHEN p.push THEN now() END
FROM (SELECT coalesce((SELECT push FROM notification_prefs WHERE learner_id = $2 AND kind = 'exam'), true) AS push) p
ON CONFLICT (learner_id, kind, ref) DO NOTHING`, org, learner, attempt, slug); err != nil {
		return fmt.Errorf("lost inbox item: %w", err)
	}
	return notifyExam(ctx, tx, learner, attempt, "lost")
}

// LoseExamDue is step 7: an attempt, paused or running before its deadline or submitted with no detached disk, whose machine is lost (R68, R78). It reports
// false when the attempt was no longer in that case.
func (s *Store) LoseExamDue(ctx context.Context, d ExamDue) (bool, error) {
	tx, err := s.beginExamTx(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	state, ok, err := lockExamAttempt(ctx, tx, d.Learner, d.Attempt)
	if err != nil || !ok || (state != "running" && state != "paused" && state != "submitted") {
		return false, err
	}
	var due bool
	if err := tx.QueryRow(ctx, `SELECT (a.state IN ('paused', 'submitted') OR a.deadline > clock_timestamp()) AND (a.state <> 'submitted' OR `+diskNotDetached+`) AND `+newestMachineLost+` FROM exam_attempts a WHERE a.id = $1`, d.Attempt).Scan(&due); err != nil {
		return false, fmt.Errorf("read attempt: %w", err)
	}
	if !due {
		return false, nil
	}
	if err := loseExam(ctx, tx, d.Attempt, d.Learner); err != nil {
		return false, err
	}
	return true, commitExam(ctx, tx)
}

// CloseExamDefend is step 5: defend closes 30 minutes after submit when nobody closed it (the learner's own close
// sets defend_closed_at first). It reports false when it was already closed.
func (s *Store) CloseExamDefend(ctx context.Context, d ExamDue) (bool, error) {
	tx, err := s.beginExamTx(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	var learner pgtype.UUID
	err = tx.QueryRow(ctx, `UPDATE exam_attempts SET defend_closed_at = clock_timestamp(), updated_at = now()
WHERE id = $1 AND state = 'submitted' AND defend_closed_at IS NULL AND submitted_at + interval '30 minutes' <= clock_timestamp()
RETURNING learner_id`, d.Attempt).Scan(&learner)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("close defend: %w", err)
	}
	if err := notifyExam(ctx, tx, learner, d.Attempt, "submitted"); err != nil {
		return false, err
	}
	return true, commitExam(ctx, tx)
}

// PublishExam is step 6 (R62): publish_attempt takes the learner and then the attempt itself. Its answer is published,
// or review, which moves the attempt to grade_pending here. It returns the state the attempt reached, or "" when the
// attempt was no longer submitted and ready to publish (nothing is written).
func (s *Store) PublishExam(ctx context.Context, d ExamDue) (string, error) {
	tx, err := s.beginExamTx(ctx)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	state, ok, err := lockExamAttempt(ctx, tx, d.Learner, d.Attempt)
	if err != nil || !ok || state != "submitted" {
		return "", err
	}
	var due bool
	if err := tx.QueryRow(ctx, `SELECT provisional_result IS NOT NULL AND defend_closed_at IS NOT NULL FROM exam_attempts WHERE id = $1`, d.Attempt).Scan(&due); err != nil {
		return "", fmt.Errorf("read attempt: %w", err)
	}
	if !due {
		return "", nil
	}
	var outcome string
	if err := tx.QueryRow(ctx, `SELECT publish_attempt($1)`, d.Attempt).Scan(&outcome); err != nil {
		return "", fmt.Errorf("publish: %w", err)
	}
	state = outcome
	if outcome == "review" {
		state = "grade_pending"
		if _, err := tx.Exec(ctx, `UPDATE exam_attempts SET state = 'grade_pending', updated_at = now() WHERE id = $1 AND state = 'submitted'`, d.Attempt); err != nil {
			return "", fmt.Errorf("grade pending: %w", err)
		}
	}
	if err := notifyExam(ctx, tx, d.Learner, d.Attempt, state); err != nil {
		return "", err
	}
	return state, commitExam(ctx, tx)
}
