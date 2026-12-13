package repo

import (
	"context"
	"fmt"
)

// DetachExam closes the evidence step (R71) once the runner confirmed the detach of l's disk. In one transaction, in the
// lock order learner, attempt, machine, it sets detached_at on the machine's teardown_jobs row (guarded on it being null)
// and moves the machine to stopping with submitted. The row is written even when the learner, the attempt or the machine
// is gone (a void or delete_learner ran meanwhile), so the disk is never stranded; the attempt lock comes before
// detached_at, which is what the guard of R78 relies on. It reports whether the machine moved.
func (s *Store) DetachExam(ctx context.Context, l MachineLease) (bool, error) {
	tx, err := s.beginExamTx(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	state, attemptFound, err := lockExamAttempt(ctx, tx, l.LearnerID, l.AttemptID)
	if err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `UPDATE teardown_jobs SET detached_at = now(), updated_at = now()
WHERE kind = 'disk' AND resource_id = $1::uuid::text AND detached_at IS NULL`, l.RunnerID); err != nil {
		return false, fmt.Errorf("record detach: %w", err)
	}
	tag, err := tx.Exec(ctx, `UPDATE machines SET state = 'stopping', end_reason = 'submitted', lease_until = NULL, updated_at = now()
WHERE id = $1 AND state = 'checking' AND runner_id IS NOT DISTINCT FROM $2::uuid`, l.ID, l.RunnerID)
	if err != nil {
		return false, fmt.Errorf("stop machine: %w", err)
	}
	moved := tag.RowsAffected() == 1
	if moved && attemptFound {
		if err := notifyExam(ctx, tx, l.LearnerID, l.AttemptID, state); err != nil {
			return false, err
		}
	}
	return moved, commitExam(ctx, tx)
}

// LoseCheckingMachine fails a checking exam machine the runner no longer has (R71, R78), after the runner freed what
// the container left: state failed, end_reason lost, ids cleared, the row the reconciler would write
// (loseMachinesSQL). It takes the locks in DetachExam's order and is guarded on checking and the runner id, so a void
// or a delete_learner that moved the row first leaves it alone. It reports whether the machine moved; the sweeper's
// step 7 then loses the attempt.
func (s *Store) LoseCheckingMachine(ctx context.Context, l MachineLease) (bool, error) {
	tx, err := s.beginExamTx(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if _, _, err := lockExamAttempt(ctx, tx, l.LearnerID, l.AttemptID); err != nil {
		return false, err
	}
	tag, err := tx.Exec(ctx, `UPDATE machines SET state = 'failed', end_reason = 'lost', ended_at = clock_timestamp(), failure_detail = 'instance_missing',
    runner_id = NULL, instance_id = NULL, private_ip = NULL, lease_until = NULL, updated_at = now()
WHERE id = $1 AND state = 'checking' AND runner_id IS NOT DISTINCT FROM $2::uuid`, l.ID, l.RunnerID)
	if err != nil {
		return false, fmt.Errorf("lose checking machine: %w", err)
	}
	return tag.RowsAffected() == 1, commitExam(ctx, tx)
}
