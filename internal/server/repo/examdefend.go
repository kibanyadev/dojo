package repo

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// ErrExamDefendClosed is a defend save or close with no open defend: no submitted attempt, the window gone, or a close
// already made.
var ErrExamDefendClosed = errors.New("exam defend is closed")

const defendWindow = "interval '30 minutes'"

// ExamDefend is the defend step of a submitted attempt: the three questions, the saved answers, and when it closes.
type ExamDefend struct {
	Questions, Answers []string
	ClosesAt           time.Time
	Closed             bool
	Preparing          bool // the questions are not written yet (R81)
}

func (s *Store) examDefend(ctx context.Context, attempt pgtype.UUID) (*ExamDefend, error) {
	d := &ExamDefend{Questions: []string{}, Answers: []string{}}
	var closed, closes pgtype.Timestamptz
	if err := s.pool.QueryRow(ctx, `SELECT defend_opened_at + `+defendWindow+`, defend_closed_at FROM exam_attempts WHERE id = $1`, attempt).Scan(&closes, &closed); err != nil {
		return nil, fmt.Errorf("exam defend: %w", err)
	}
	d.ClosesAt, d.Closed, d.Preparing = closes.Time, closed.Valid, !closes.Valid
	rows, err := s.pool.Query(ctx, `SELECT question, answer FROM exam_defense WHERE attempt_id = $1 ORDER BY position`, attempt)
	if err != nil {
		return nil, fmt.Errorf("exam defend rows: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var q, a string
		if err := rows.Scan(&q, &a); err != nil {
			return nil, fmt.Errorf("scan defend: %w", err)
		}
		d.Questions, d.Answers = append(d.Questions, q), append(d.Answers, a)
	}
	return d, rows.Err()
}

// SaveExamDefend writes the draft answer to question n (1 to 3) of the learner's submitted attempt and returns when it
// was saved. The guard (submitted, not closed, inside the 30 minutes) is checked again in the UPDATE.
func (s *Store) SaveExamDefend(ctx context.Context, learner pgtype.UUID, n int, answer string) (time.Time, error) {
	tx, err := s.beginExamTx(ctx)
	if err != nil {
		return time.Time{}, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	attempt, state, found, err := lockOpenExam(ctx, tx, learner)
	if err != nil {
		return time.Time{}, err
	}
	if !found || state != "submitted" {
		return time.Time{}, ErrExamDefendClosed
	}
	var saved time.Time
	err = tx.QueryRow(ctx, `UPDATE exam_defense d SET answer = $3, saved_at = clock_timestamp(), updated_at = now()
FROM exam_attempts a WHERE a.id = $1 AND d.attempt_id = a.id AND d.position = $2 AND a.state = 'submitted'
  AND a.defend_closed_at IS NULL AND a.defend_opened_at + `+defendWindow+` > clock_timestamp() RETURNING d.saved_at`, attempt, n, answer).Scan(&saved)
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, ErrExamDefendClosed
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("save defend: %w", err)
	}
	return saved, commitExam(ctx, tx)
}

// CloseExamDefendByLearner closes the learner's own defend, answered or skipped, and announces it. The sweeper's close
// at 30 minutes is CloseExamDefend.
func (s *Store) CloseExamDefendByLearner(ctx context.Context, learner pgtype.UUID, skipped bool) error {
	tx, err := s.beginExamTx(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	attempt, state, found, err := lockOpenExam(ctx, tx, learner)
	if err != nil {
		return err
	}
	if !found || state != "submitted" {
		return ErrExamDefendClosed
	}
	tag, err := tx.Exec(ctx, `UPDATE exam_attempts SET defend_closed_at = clock_timestamp(), defend_skipped = $2, updated_at = now()
WHERE id = $1 AND state = 'submitted' AND defend_closed_at IS NULL AND defend_opened_at + `+defendWindow+` > clock_timestamp()`, attempt, skipped)
	if err != nil {
		return fmt.Errorf("close defend: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrExamDefendClosed
	}
	if err := notifyExam(ctx, tx, learner, attempt, "submitted"); err != nil {
		return err
	}
	return commitExam(ctx, tx)
}
