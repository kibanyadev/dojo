package repo

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// TimerEnding is a learner's lab row that a timer moved (design 3.11). State is where it went: stopping for a
// row with an instance (the worker's destroy writes the final state), failed or destroyed for a queued row,
// which holds none (R20).
type TimerEnding struct {
	ID        pgtype.UUID
	LearnerID pgtype.UUID
	ItemID    string
	EndReason string
	State     string
}

// timerWhere are the predicates of the timers. Each runs on rows locked with SKIP LOCKED, so two API
// tasks never move the same row, and the update is the guard: a row that is no longer overdue is not selected.
// Pool rows (no learner) are never touched here: PR 19's pool balance rotates them.
const (
	// R6: the 90 minute cap from ready. running is M5b's state; it shares the cap.
	whereExpired = `state IN ('ready', 'running') AND expires_at <= clock_timestamp()`
	// R34: a running lab whose hours ran out. Listed after expiry, so a tie reads expired.
	whereQuotaEnded = `state = 'running' AND quota_ends_at <= clock_timestamp()`
	// A start that did not become ready in 10 minutes, restarts included (tries never reset the deadline).
	wherePreparingTimeout = `state = 'preparing' AND expires_at <= clock_timestamp()`
	whereQueueTimeout     = `state = 'queued' AND expires_at <= clock_timestamp()`
	// The learner is suspended: every active lab of theirs ends. checking is M5b's, left to its own check.
	whereSuspendedHeld = `state IN ('preparing', 'ready', 'running', 'paused')
        AND EXISTS (SELECT 1 FROM learners l WHERE l.id = machines.learner_id AND l.suspended_at IS NOT NULL)`
	whereSuspendedQueued = `state = 'queued'
        AND EXISTS (SELECT 1 FROM learners l WHERE l.id = machines.learner_id AND l.suspended_at IS NOT NULL)`
)

// timerStopSQL moves overdue rows that hold or may hold an instance to stopping with their reason; lease_until is freed so the
// worker destroys them on its next tick. $1 reason, $2 detail (empty is null), $3 batch, $4 the learners locked first:
// leaving ready or running fires close_hosted_session, which queues E4 and takes the learner (#426).
func timerStopSQL(where string) string {
	return `WITH due AS (
    SELECT id FROM machines WHERE kind = 'lab' AND learner_id = ANY($4::uuid[]) AND ` + where + `
    ORDER BY created_at, id LIMIT $3 FOR UPDATE SKIP LOCKED)
UPDATE machines m SET state = 'stopping', end_reason = $1::text, failure_detail = nullif($2::text, ''),
    lease_until = NULL, updated_at = now()
FROM due WHERE m.id = due.id
RETURNING m.id, m.learner_id, coalesce(m.item_id, ''), m.state, m.queued_at`
}

// timerEndSQL ends overdue queued rows at once: no instance exists, so no destroy is owed (R20).
// $1 final state, $2 reason, $3 batch.
func timerEndSQL(where string) string {
	return `WITH due AS (
    SELECT id FROM machines WHERE kind = 'lab' AND learner_id IS NOT NULL AND ` + where + `
    ORDER BY queued_at, id LIMIT $3 FOR UPDATE SKIP LOCKED)
UPDATE machines m SET state = $1::text, end_reason = $2::text, ended_at = clock_timestamp(),
    lease_until = NULL, updated_at = now()
FROM due WHERE m.id = due.id
RETURNING m.id, m.learner_id, coalesce(m.item_id, ''), m.state, m.queued_at`
}

type machineTimer struct {
	sql    string
	args   func(limit int) []any
	reason string
	// stopWhere and detail are set on a timer that stops held rows: the exam machines it covers run the same
	// predicate through stopExamRows, which locks the attempt first (R50).
	stopWhere, detail string
}

func stopTimer(where, reason, detail string) machineTimer {
	return machineTimer{sql: timerStopSQL(where), reason: reason, stopWhere: where, detail: detail,
		args: func(n int) []any { return []any{reason, detail, n} }}
}

func endTimer(where, state, reason string) machineTimer {
	return machineTimer{sql: timerEndSQL(where), reason: reason,
		args: func(n int) []any { return []any{state, reason, n} }}
}

// machineTimers in the order a tick runs them: suspension first, so a suspended learner's queued start is not
// also timed out, then the three deadlines.
var machineTimers = []machineTimer{
	endTimer(whereSuspendedQueued, "destroyed", "suspended"),
	stopTimer(whereSuspendedHeld, "suspended", ""),
	endTimer(whereQueueTimeout, "failed", "queue_timeout"),
	stopTimer(wherePreparingTimeout, "start_failed", "preparing_timeout"),
	stopTimer(whereExpired, "expired", ""),
	stopTimer(whereQuotaEnded, "quota", ""),
}

// RunMachineTimers runs every timer once, each moving at most limit rows in its own transaction that also sends
// `event: machine` to each owner (and to the learners queued behind a row that left the line). One timer
// failing does not stop the others: what moved is returned together with the joined errors.
func (s *Store) RunMachineTimers(ctx context.Context, limit int) ([]TimerEnding, error) {
	var out []TimerEnding
	var errs []error
	for _, t := range machineTimers {
		got, err := s.runTimer(ctx, t, limit)
		out = append(out, got...)
		if err != nil {
			errs = append(errs, fmt.Errorf("timer %s: %w", t.reason, err))
		}
		if t.stopWhere == "" {
			continue
		}
		got, err = s.stopExamRows(ctx, t, limit)
		out = append(out, got...)
		if err != nil {
			errs = append(errs, fmt.Errorf("exam timer %s: %w", t.reason, err))
		}
	}
	return out, errors.Join(errs...)
}

// stopExamRows is a stopping timer for exam machines. The learners of the due rows are locked first (KEY SHARE, in id
// order), then their attempts in id order, and only rows whose attempt was locked are moved: the lock order of every
// exam transaction is learner, attempt, machine (#422). An attempt that was preparing goes back to preflight in the
// same transaction (R50); another state (a running attempt whose machine expired) is left for the sweeper (R68).
func (s *Store) stopExamRows(ctx context.Context, t machineTimer, limit int) ([]TimerEnding, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	due, err := tx.Query(ctx, `SELECT learner_id, attempt_id FROM machines WHERE kind = 'exam' AND learner_id IS NOT NULL AND attempt_id IS NOT NULL AND `+t.stopWhere+`
    ORDER BY created_at, id LIMIT $1`, limit)
	if err != nil {
		return nil, fmt.Errorf("find due: %w", err)
	}
	var dueLearners, dueAttempts []pgtype.UUID
	for due.Next() {
		var l, a pgtype.UUID
		if err := due.Scan(&l, &a); err != nil {
			due.Close()
			return nil, fmt.Errorf("find due: %w", err)
		}
		dueLearners, dueAttempts = append(dueLearners, l), append(dueAttempts, a)
	}
	due.Close()
	if err := due.Err(); err != nil {
		return nil, fmt.Errorf("find due: %w", err)
	}
	if len(dueAttempts) == 0 {
		return nil, nil
	}
	learners, err := lockLearnersShared(ctx, tx, dueLearners)
	if err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `SELECT id, state FROM exam_attempts WHERE id = ANY($1::uuid[]) AND learner_id = ANY($2::uuid[]) ORDER BY id FOR UPDATE`, dueAttempts, learners)
	if err != nil {
		return nil, fmt.Errorf("lock attempts: %w", err)
	}
	type locked struct {
		id    pgtype.UUID
		state string
	}
	var attempts []locked
	var ids []pgtype.UUID
	for rows.Next() {
		var a locked
		if err := rows.Scan(&a.id, &a.state); err != nil {
			rows.Close()
			return nil, fmt.Errorf("lock attempts: %w", err)
		}
		attempts, ids = append(attempts, a), append(ids, a.id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("lock attempts: %w", err)
	}
	if len(ids) == 0 {
		return nil, nil
	}
	moved, err := tx.Query(ctx, `UPDATE machines SET state = 'stopping', end_reason = $1::text, failure_detail = nullif($2::text, ''),
    lease_until = NULL, updated_at = now()
WHERE kind = 'exam' AND learner_id IS NOT NULL AND attempt_id = ANY($3::uuid[]) AND `+t.stopWhere+`
RETURNING id, learner_id, attempt_id`, t.reason, t.detail, ids)
	if err != nil {
		return nil, fmt.Errorf("stop machines: %w", err)
	}
	var out []TimerEnding
	owners := map[pgtype.UUID]pgtype.UUID{} // attempt to learner
	for moved.Next() {
		e := TimerEnding{EndReason: t.reason, State: "stopping"}
		var attempt pgtype.UUID
		if err := moved.Scan(&e.ID, &e.LearnerID, &attempt); err != nil {
			moved.Close()
			return nil, fmt.Errorf("stop machines: %w", err)
		}
		out, owners[attempt] = append(out, e), e.LearnerID
	}
	moved.Close()
	if err := moved.Err(); err != nil {
		return nil, fmt.Errorf("stop machines: %w", err)
	}
	for _, a := range attempts {
		learner, ok := owners[a.id]
		if !ok {
			continue
		}
		state := a.state
		if state == "preparing" {
			if _, err := tx.Exec(ctx, `UPDATE exam_attempts SET state = 'preflight', updated_at = now() WHERE id = $1 AND state = 'preparing'`, a.id); err != nil {
				return nil, fmt.Errorf("back to preflight: %w", err)
			}
			state = "preflight"
		}
		if err := notifyExam(ctx, tx, learner, a.id, state); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit: %w", err)
	}
	return out, nil
}

// lockDueLabLearners locks, KEY SHARE in id order, the learners of the lab rows a stopping timer is about to move
// (lock order: learner, attempt, machine; #426) and returns the ones that still exist.
func lockDueLabLearners(ctx context.Context, tx pgx.Tx, where string, limit int) ([]pgtype.UUID, error) {
	rows, err := tx.Query(ctx, `SELECT DISTINCT learner_id FROM (SELECT learner_id FROM machines
WHERE kind = 'lab' AND learner_id IS NOT NULL AND `+where+` ORDER BY created_at, id LIMIT $1) due`, limit)
	if err != nil {
		return nil, fmt.Errorf("find due learners: %w", err)
	}
	owners, err := pgx.CollectRows(rows, pgx.RowTo[pgtype.UUID])
	if err != nil {
		return nil, fmt.Errorf("find due learners: %w", err)
	}
	if len(owners) == 0 {
		return nil, nil
	}
	return lockLearnersShared(ctx, tx, owners)
}

func (s *Store) runTimer(ctx context.Context, t machineTimer, limit int) ([]TimerEnding, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	args := t.args(limit)
	if t.stopWhere != "" {
		learners, err := lockDueLabLearners(ctx, tx, t.stopWhere, limit)
		if err != nil {
			return nil, err
		}
		if len(learners) == 0 {
			return nil, nil
		}
		args = append(args, learners)
	}
	rows, err := tx.Query(ctx, t.sql, args...)
	if err != nil {
		return nil, fmt.Errorf("update: %w", err)
	}
	var out []TimerEnding
	var first pgtype.Timestamptz // the earliest queued_at among rows that left the line
	var firstID pgtype.UUID
	for rows.Next() {
		e := TimerEnding{EndReason: t.reason}
		var queued pgtype.Timestamptz
		if err := rows.Scan(&e.ID, &e.LearnerID, &e.ItemID, &e.State, &queued); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan: %w", err)
		}
		if queued.Valid && (e.State == "failed" || e.State == "destroyed") && (!first.Valid || queued.Time.Before(first.Time)) {
			first, firstID = queued, e.ID
		}
		out = append(out, e)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("update: %w", err)
	}
	if len(out) == 0 {
		return nil, nil
	}
	for _, e := range out {
		if err := notifyMachine(ctx, tx, e.LearnerID, e.ID, e.State); err != nil {
			return nil, err
		}
	}
	if first.Valid {
		if err := notifyBehind(ctx, tx, s, first, firstID); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit: %w", err)
	}
	return out, nil
}

// notifyBehind tells every learner still queued after the earliest row that left the line that their position
// moved.
func notifyBehind(ctx context.Context, tx pgx.Tx, s *Store, at pgtype.Timestamptz, id pgtype.UUID) error {
	behind, err := s.q.WithTx(tx).ListQueuedBehind(ctx, ListQueuedBehindParams{QueuedAt: at, ID: id})
	if err != nil {
		return fmt.Errorf("list queue: %w", err)
	}
	for _, b := range behind {
		if err := notifyMachine(ctx, tx, b.LearnerID, b.ID, "queued"); err != nil {
			return err
		}
	}
	return nil
}
