package repo

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// ActivityLockKey is the activity poll's advisory lock, (4, 2) (R16, R30).
const ActivityLockKey = 2

// whereIdle is R31: 15 minutes without activity, counted from ready_at while nobody ever connected. The 15 is a
// constant, not a flag.
const whereIdle = `state IN ('ready', 'running') AND coalesce(last_activity_at, ready_at) <= clock_timestamp() - interval '15 minutes'`

// WithActivityLock runs fn while one transaction holds pg_try_advisory_xact_lock(4, 2); false means another task
// polls. Like the reconcile lock it holds nothing else, so fn may call the runner.
func (s *Store) WithActivityLock(ctx context.Context, fn func(context.Context) error) (bool, error) {
	return s.withTryLock(ctx, ReconcileLockClass, ActivityLockKey, fn)
}

// OpenHostedSession opens the session of a ready lab, or of a ready exam machine (openExamSession) the runner reported (R32), in one transaction: it sets
// started_at to least(greatest(first, ready_at), the database clock) so a runner clock ahead never puts a session in
// the future, reads quota_ends_at before the insert (R34), inserts the session and moves the row ready to running
// with its first activity (capped at the database clock too). It reports false for an id that is not a ready lab.
func (s *Store) OpenHostedSession(ctx context.Context, runnerID string, first, last time.Time) (bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	// Lock order (3.13): the learner before the machine, as delete_learner takes them. The learner is read without a
	// lock, locked KEY SHARE, and the row is then locked and checked against that learner.
	var id, org, learner pgtype.UUID
	var started time.Time
	err = tx.QueryRow(ctx, `SELECT learner_id FROM machines WHERE runner_id = $1::uuid AND kind = 'lab' AND state = 'ready' AND learner_id IS NOT NULL`, runnerID).Scan(&learner)
	if err == nil {
		var one int
		err = tx.QueryRow(ctx, `SELECT 1 FROM learners WHERE id = $1 FOR KEY SHARE`, learner).Scan(&one)
	}
	if err == nil {
		err = tx.QueryRow(ctx, `SELECT m.id, m.org_id, least(greatest($2::timestamptz, coalesce(m.ready_at, clock_timestamp())), clock_timestamp())
FROM machines m WHERE m.runner_id = $1::uuid AND m.kind = 'lab' AND m.state = 'ready' AND m.learner_id = $3
FOR UPDATE OF m`, runnerID, first, learner).Scan(&id, &org, &started)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		// Free this connection first: the exam path opens its own transaction.
		_ = tx.Rollback(context.WithoutCancel(ctx))
		return s.openExamSession(ctx, runnerID, first, last)
	}
	if err != nil {
		return false, fmt.Errorf("read ready lab: %w", err)
	}
	ends, err := QuotaEndsAt(ctx, tx, learner, started)
	if err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO hosted_sessions (org_id, learner_id, machine_id, started_at) VALUES ($1, $2, $3, $4)`, org, learner, id, started); err != nil {
		return false, fmt.Errorf("insert session: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE machines SET state = 'running', last_activity_at = greatest(least($2::timestamptz, clock_timestamp()), $4::timestamptz),
quota_ends_at = $3, updated_at = now() WHERE id = $1 AND state = 'ready'`, id, last, ends, started); err != nil {
		return false, fmt.Errorf("move to running: %w", err)
	}
	if err := notifyMachine(ctx, tx, learner, id, "running"); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit: %w", err)
	}
	return true, nil
}

// TouchMachineActivity moves a running lab's last_activity_at forward to the runner's report, never backward and
// never past the database clock. It sends no event: the poll only announces state changes.
func (s *Store) TouchMachineActivity(ctx context.Context, runnerID string, last time.Time) error {
	_, err := s.pool.Exec(ctx, `UPDATE machines SET last_activity_at = least($2::timestamptz, clock_timestamp()), updated_at = now()
WHERE runner_id = $1::uuid AND kind IN ('lab', 'exam') AND state = 'running'
  AND (last_activity_at IS NULL OR last_activity_at < least($2::timestamptz, clock_timestamp()))`, runnerID, last)
	if err != nil {
		return fmt.Errorf("touch activity: %w", err)
	}
	return nil
}

// StopIdleMachines sends the labs that went idle (R31) to stopping with end_reason idle, the stop path of R20.
// The poll calls it only after a runner report that was read and written.
func (s *Store) StopIdleMachines(ctx context.Context, limit int) ([]TimerEnding, error) {
	return s.runTimer(ctx, stopTimer(whereIdle, "idle", ""), limit)
}

// QueueHoursMail queues E4 for every learner with an open session (R36), as of the month the session started.
func (s *Store) QueueHoursMail(ctx context.Context) error {
	_, err := s.pool.Exec(ctx, `SELECT queue_hours_mail(learner_id, started_at) FROM
(SELECT DISTINCT ON (learner_id) learner_id, started_at FROM hosted_sessions WHERE ended_at IS NULL AND counted_as = 'allowance' ORDER BY learner_id, started_at) s`)
	if err != nil {
		return fmt.Errorf("queue hours mail: %w", err)
	}
	return nil
}
