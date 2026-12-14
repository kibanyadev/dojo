package repo

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

var (
	// ErrAppealNotFound is an attempt that is not the learner's or is gone.
	ErrAppealNotFound = errors.New("exam attempt not found")
	// ErrAppealClosed is an attempt that is not a published Not yet, or whose appeal window has passed (R85).
	ErrAppealClosed = errors.New("exam appeal closed")
	// ErrAppealExists is an attempt that already has its one appeal.
	ErrAppealExists = errors.New("exam appeal exists")
)

// ExamAppealView is the attempt's appeal as the learner reads it; Note is set once resolved and not voided.
type ExamAppealView struct {
	State, Reason, Note string
	CreatedAt           pgtype.Timestamptz
	ResolvedAt          pgtype.Timestamptz
}

// AppealExam opens the learner's one appeal of an attempt (R85). Ownership and the existing appeal are read under the
// lock order of 3.13 in the insert's own transaction, so neither can race it; the trigger of 00047 does the state,
// result and window checks and moves the attempt to appealed.
func (s *Store) AppealExam(ctx context.Context, learner, attempt pgtype.UUID, reason string) error {
	tx, err := s.beginExamTx(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if _, ok, err := lockExamAttempt(ctx, tx, learner, attempt); err != nil || !ok {
		if err == nil {
			err = ErrAppealNotFound
		}
		return err
	}
	var exists bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM exam_appeals WHERE attempt_id = $1)`, attempt).Scan(&exists); err != nil {
		return fmt.Errorf("read appeal: %w", err)
	}
	if exists {
		return ErrAppealExists
	}
	if _, err := tx.Exec(ctx, `INSERT INTO exam_appeals (attempt_id, reason) VALUES ($1, $2)`, attempt, reason); err != nil {
		var pe *pgconn.PgError
		if errors.As(err, &pe) && pe.Code == "23514" {
			return ErrAppealClosed
		}
		return fmt.Errorf("insert appeal: %w", err)
	}
	if err := notifyExam(ctx, tx, learner, attempt, "appealed"); err != nil {
		return err
	}
	return commitExam(ctx, tx)
}

// examAppeal returns nil when the attempt has no appeal.
func (s *Store) examAppeal(ctx context.Context, attempt pgtype.UUID) (*ExamAppealView, error) {
	var a ExamAppealView
	var note *string
	err := s.pool.QueryRow(ctx, `SELECT state, reason, resolution_note, created_at, resolved_at FROM exam_appeals WHERE attempt_id = $1`, attempt).
		Scan(&a.State, &a.Reason, &note, &a.CreatedAt, &a.ResolvedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("exam appeal: %w", err)
	}
	if note != nil {
		a.Note = *note
	}
	return &a, nil
}
