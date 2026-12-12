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
