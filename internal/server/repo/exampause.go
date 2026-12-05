package repo

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgtype"
)

var (
	// ErrPauseUsed is a second pause of one attempt (R56).
	ErrPauseUsed = errors.New("exam pause already used")
	// ErrNoPause is a pause of an exam whose pause_s is 0.
	ErrNoPause = errors.New("exam has no pause")
	// ErrExamNotPaused is a resume of an attempt that is not paused.
	ErrExamNotPaused = errors.New("exam is not paused")
)

// PauseExam is the learner's one pause: a running attempt before its deadline moves to paused, once (R56). The runner
// step (closing access) is the caller's, after the commit. It returns the attempt's id.
func (s *Store) PauseExam(ctx context.Context, learner pgtype.UUID) (pgtype.UUID, error) {
	tx, err := s.beginExamTx(ctx)
	if err != nil {
		return pgtype.UUID{}, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	attempt, state, found, err := lockOpenExam(ctx, tx, learner)
	if err != nil {
		return attempt, err
	}
	if !found || state != "running" {
		return attempt, ErrExamNotRunning
	}
	var pauseS int
	var used, past bool
	if err := tx.QueryRow(ctx, `SELECT coalesce((def_snapshot->>'pause_s')::int, 0), pause_used, deadline <= clock_timestamp()
FROM exam_attempts WHERE id = $1`, attempt).Scan(&pauseS, &used, &past); err != nil {
		return attempt, fmt.Errorf("read attempt: %w", err)
	}
	switch {
	case past:
		return attempt, ErrExamNotRunning
	case pauseS == 0:
		return attempt, ErrNoPause
	case used:
		return attempt, ErrPauseUsed
	}
	tag, err := tx.Exec(ctx, `UPDATE exam_attempts SET state = 'paused', paused_at = clock_timestamp(), pause_used = true, updated_at = now()
WHERE id = $1 AND deadline > clock_timestamp()`, attempt)
	if err != nil {
		return attempt, fmt.Errorf("pause: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return attempt, ErrExamNotRunning
	}
	if err := notifyExam(ctx, tx, learner, attempt, "paused"); err != nil {
		return attempt, err
	}
	return attempt, commitExam(ctx, tx)
}

// ResumeExam is the learner's resume: the sweeper's resumeExam without the pause_s wait. Access is left closed, so the
// caller's Open (or the sweeper) writes the key back. It returns the attempt's id.
func (s *Store) ResumeExam(ctx context.Context, learner pgtype.UUID) (pgtype.UUID, error) {
	tx, err := s.beginExamTx(ctx)
	if err != nil {
		return pgtype.UUID{}, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	attempt, state, found, err := lockOpenExam(ctx, tx, learner)
	if err != nil {
		return attempt, err
	}
	if !found || state != "paused" {
		return attempt, ErrExamNotPaused
	}
	moved, err := resumeExam(ctx, tx, attempt, false)
	if err != nil {
		return attempt, err
	}
	if !moved {
		return attempt, ErrExamNotPaused
	}
	return attempt, commitExam(ctx, tx)
}
