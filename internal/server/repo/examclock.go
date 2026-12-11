package repo

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

var (
	// ErrExamTerminalNone is a terminal open with no attempt that has a machine to open.
	ErrExamTerminalNone = errors.New("no exam machine to open")
	// ErrExamNotReady is a terminal open before the machine is ready or after it left.
	ErrExamNotReady = errors.New("exam machine is not ready")
	// ErrExamPaused is a terminal open while the attempt is paused (R56).
	ErrExamPaused = errors.New("exam is paused")
)

// startExamClock moves a preparing attempt to running (R54) inside tx, which already holds the attempt's row lock:
// deadline is at plus duration_s x time_factor of the snapshot, and the machine's expires_at moves to the deadline
// plus an hour (R55). at nil means the database clock. It reports false when the attempt was not preparing.
func startExamClock(ctx context.Context, tx pgx.Tx, attempt pgtype.UUID, at any) (bool, error) {
	var learner pgtype.UUID
	err := tx.QueryRow(ctx, `UPDATE exam_attempts SET state = 'running', started_at = coalesce($2::timestamptz, clock_timestamp()),
    deadline = coalesce($2::timestamptz, clock_timestamp()) + make_interval(secs => ((def_snapshot->>'duration_s')::int * time_factor)::float8),
    updated_at = now()
WHERE id = $1 AND state = 'preparing' RETURNING learner_id`, attempt, at).Scan(&learner)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("start clock: %w", err)
	}
	if err := moveExamExpiry(ctx, tx, attempt); err != nil {
		return false, err
	}
	if err := notifyExam(ctx, tx, learner, attempt, "running"); err != nil {
		return false, err
	}
	return true, nil
}

// moveExamExpiry sets the attempt's live machine to expire an hour after the attempt's deadline (R55).
func moveExamExpiry(ctx context.Context, tx pgx.Tx, attempt pgtype.UUID) error {
	if _, err := tx.Exec(ctx, `UPDATE machines SET expires_at = (SELECT deadline FROM exam_attempts WHERE id = $1) + interval '1 hour', updated_at = now()
WHERE attempt_id = $1 AND state IN ('ready', 'running')`, attempt); err != nil {
		return fmt.Errorf("move expiry: %w", err)
	}
	return nil
}

// openExamSession is OpenHostedSession for a ready exam machine (R54, R55): the session counts as exam with no quota,
// the machine goes to running, and an attempt still preparing starts its clock at the session's started_at, all in
// one transaction. The attempt is locked before the machine, the order of every exam transaction.
func (s *Store) openExamSession(ctx context.Context, runnerID string, first, last time.Time) (bool, error) {
	var attempt pgtype.UUID
	err := s.pool.QueryRow(ctx, `SELECT attempt_id FROM machines WHERE runner_id = $1::uuid AND kind = 'exam' AND state = 'ready' AND attempt_id IS NOT NULL`, runnerID).Scan(&attempt)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read ready exam: %w", err)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	var state string
	if err := tx.QueryRow(ctx, `SELECT state FROM exam_attempts WHERE id = $1 FOR UPDATE`, attempt).Scan(&state); err != nil {
		return false, fmt.Errorf("lock attempt: %w", err)
	}
	if state != "preparing" && state != "running" && state != "paused" {
		return false, nil
	}
	var id, org, learner pgtype.UUID
	var started time.Time
	err = tx.QueryRow(ctx, `SELECT id, org_id, learner_id, least(greatest($2::timestamptz, coalesce(ready_at, clock_timestamp())), clock_timestamp())
FROM machines WHERE runner_id = $1::uuid AND kind = 'exam' AND state = 'ready' AND attempt_id = $3 AND learner_id IS NOT NULL FOR UPDATE`,
		runnerID, first, attempt).Scan(&id, &org, &learner, &started)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("lock ready exam: %w", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO hosted_sessions (org_id, learner_id, machine_id, started_at, counted_as) VALUES ($1, $2, $3, $4, 'exam')`, org, learner, id, started); err != nil {
		return false, fmt.Errorf("insert session: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE machines SET state = 'running', last_activity_at = greatest(least($2::timestamptz, clock_timestamp()), $3::timestamptz),
    updated_at = now() WHERE id = $1 AND state = 'ready'`, id, last, started); err != nil {
		return false, fmt.Errorf("move to running: %w", err)
	}
	if state == "preparing" {
		if _, err := startExamClock(ctx, tx, attempt, started); err != nil {
			return false, err
		}
	} else if err := notifyExam(ctx, tx, learner, attempt, state); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit: %w", err)
	}
	return true, nil
}

// ExamTerminalTarget is the machine a terminal opens.
type ExamTerminalTarget struct {
	AttemptID pgtype.UUID
	RunnerID  string
}

// ExamTerminal finds the machine of the learner's open attempt for the browser terminal (3.13). An attempt still
// preparing with its machine ready starts its clock here, in this transaction, before the caller upgrades (R54).
func (s *Store) ExamTerminal(ctx context.Context, learner pgtype.UUID) (ExamTerminalTarget, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return ExamTerminalTarget{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	var one int
	if err := tx.QueryRow(ctx, `SELECT 1 FROM learners WHERE id = $1 FOR KEY SHARE`, learner).Scan(&one); errors.Is(err, pgx.ErrNoRows) {
		return ExamTerminalTarget{}, ErrExamTerminalNone
	} else if err != nil {
		return ExamTerminalTarget{}, fmt.Errorf("lock learner: %w", err)
	}
	a, err := s.q.WithTx(tx).LockOpenExamAttempt(ctx, learner)
	if errors.Is(err, pgx.ErrNoRows) {
		return ExamTerminalTarget{}, ErrExamTerminalNone
	}
	if err != nil {
		return ExamTerminalTarget{}, fmt.Errorf("lock attempt: %w", err)
	}
	switch a.State {
	case "preparing", "running":
	case "paused":
		return ExamTerminalTarget{}, ErrExamPaused
	default:
		return ExamTerminalTarget{}, ErrExamTerminalNone
	}
	var state string
	var runner pgtype.UUID
	err = tx.QueryRow(ctx, `SELECT state, runner_id FROM machines WHERE attempt_id = $1 AND kind = 'exam' ORDER BY created_at DESC, id DESC LIMIT 1`, a.ID).Scan(&state, &runner)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && (!runner.Valid || (state != "ready" && state != "running"))) {
		return ExamTerminalTarget{}, ErrExamNotReady
	}
	if err != nil {
		return ExamTerminalTarget{}, fmt.Errorf("read machine: %w", err)
	}
	if _, err := startExamClock(ctx, tx, a.ID, nil); err != nil {
		return ExamTerminalTarget{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ExamTerminalTarget{}, fmt.Errorf("commit: %w", err)
	}
	return ExamTerminalTarget{AttemptID: a.ID, RunnerID: uuid.UUID(runner.Bytes).String()}, nil
}

// ExamTerminalStatus is what an open exam terminal watches: the attempt's state and its newest machine's end.
type ExamTerminalStatus struct {
	Found                   bool
	AttemptState            string
	MachineState, EndReason string
}

// ExamTerminalStatus reads the attempt and its newest machine for the watch loop.
func (s *Store) ExamTerminalStatus(ctx context.Context, learner, attempt pgtype.UUID) (ExamTerminalStatus, error) {
	var st ExamTerminalStatus
	err := s.pool.QueryRow(ctx, `SELECT a.state, coalesce(m.state, ''), coalesce(m.end_reason, '')
FROM exam_attempts a LEFT JOIN LATERAL (SELECT state, end_reason FROM machines WHERE attempt_id = a.id ORDER BY created_at DESC, id DESC LIMIT 1) m ON true
WHERE a.id = $1 AND a.learner_id = $2`, attempt, learner).Scan(&st.AttemptState, &st.MachineState, &st.EndReason)
	if errors.Is(err, pgx.ErrNoRows) {
		return st, nil
	}
	if err != nil {
		return st, fmt.Errorf("terminal status: %w", err)
	}
	st.Found = true
	return st, nil
}

// ExamMachine is the machine block of the attempt object (3.13): the newest machine of the attempt while it has not
// ended, with the attempt's access (R56).
type ExamMachine struct {
	State         string
	Step          string
	KeyAuthorized bool
	ReadyAt       pgtype.Timestamptz
	EndReason     pgtype.Text
	RunnerID      pgtype.UUID
	Access        string
}

func (s *Store) examMachine(ctx context.Context, attempt pgtype.UUID) (*ExamMachine, error) {
	var m ExamMachine
	err := s.pool.QueryRow(ctx, `SELECT m.state, coalesce(m.step, ''), m.key_authorized, m.ready_at, m.end_reason, m.runner_id, a.access
FROM machines m JOIN exam_attempts a ON a.id = m.attempt_id
WHERE m.attempt_id = $1 AND m.kind = 'exam' AND m.state IN ('preparing', 'ready', 'running', 'paused', 'stopping')
ORDER BY m.created_at DESC, m.id DESC LIMIT 1`, attempt).Scan(&m.State, &m.Step, &m.KeyAuthorized, &m.ReadyAt, &m.EndReason, &m.RunnerID, &m.Access)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("exam machine: %w", err)
	}
	return &m, nil
}
