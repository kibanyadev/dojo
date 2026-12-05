package repo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

// ErrExamItemNotFound is a save for an item that is not a rubric item of the attempt's snapshot.
var ErrExamItemNotFound = errors.New("not a rubric item of the attempt")

// ExamAnswer is one saved answer box.
type ExamAnswer struct {
	Body    string
	SavedAt time.Time
}

// ExamWork is what a running attempt shows beyond its row (3.13, R67): the snapshot's parts, items and messages, and
// the answers saved so far by item code. The rubrics are not in it.
type ExamWork struct {
	Parts, Items, Messages json.RawMessage
	Answers                map[string]ExamAnswer
}

func (s *Store) examWork(ctx context.Context, attempt pgtype.UUID) (*ExamWork, error) {
	w := &ExamWork{Answers: map[string]ExamAnswer{}}
	if err := s.pool.QueryRow(ctx, `SELECT coalesce(def_snapshot->'parts', '[]'), coalesce(def_snapshot->'items', '[]'),
       coalesce(def_snapshot->'variant'->'parts', '{}') FROM exam_attempts WHERE id = $1`, attempt).Scan(&w.Parts, &w.Items, &w.Messages); err != nil {
		return nil, fmt.Errorf("exam work: %w", err)
	}
	rows, err := s.pool.Query(ctx, `SELECT item_code, body, saved_at FROM exam_artifacts WHERE attempt_id = $1`, attempt)
	if err != nil {
		return nil, fmt.Errorf("exam answers: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var code string
		var a ExamAnswer
		if err := rows.Scan(&code, &a.Body, &a.SavedAt); err != nil {
			return nil, fmt.Errorf("scan answer: %w", err)
		}
		w.Answers[code] = a
	}
	return w, rows.Err()
}

// SaveExamAnswer writes one answer box of the learner's running attempt and returns when it was saved. The attempt row
// is held, so a pause or submit that committed first is seen; the write is guarded on running and the deadline again in
// SQL, and by the 00039 trigger on the database clock (R57). The item must be a rubric item of the snapshot.
func (s *Store) SaveExamAnswer(ctx context.Context, learner pgtype.UUID, item, body string) (time.Time, error) {
	tx, err := s.beginExamTx(ctx)
	if err != nil {
		return time.Time{}, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	attempt, state, found, err := lockOpenExam(ctx, tx, learner)
	if err != nil {
		return time.Time{}, err
	}
	if !found || state != "running" {
		return time.Time{}, ErrExamNotRunning
	}
	var open, known bool
	if err := tx.QueryRow(ctx, `SELECT a.deadline > clock_timestamp(), EXISTS (SELECT 1 FROM jsonb_array_elements(a.def_snapshot->'items') i
  WHERE i->>'kind' = 'rubric' AND i->>'code' = $2) FROM exam_attempts a WHERE a.id = $1`, attempt, item).Scan(&open, &known); err != nil {
		return time.Time{}, fmt.Errorf("read attempt: %w", err)
	}
	if !open {
		return time.Time{}, ErrExamNotRunning
	}
	if !known {
		return time.Time{}, ErrExamItemNotFound
	}
	var saved time.Time
	err = tx.QueryRow(ctx, `INSERT INTO exam_artifacts (org_id, attempt_id, item_code, body)
SELECT a.org_id, a.id, $2, $3 FROM exam_attempts a WHERE a.id = $1 AND a.state = 'running' AND a.deadline > clock_timestamp()
ON CONFLICT (attempt_id, item_code) DO UPDATE SET body = EXCLUDED.body, saved_at = clock_timestamp(), updated_at = now()
RETURNING saved_at`, attempt, item, body).Scan(&saved)
	var pe *pgconn.PgError
	switch {
	case errors.Is(err, pgx.ErrNoRows), errors.As(err, &pe) && pe.Code == "23514":
		return time.Time{}, ErrExamNotRunning
	case err != nil:
		return time.Time{}, fmt.Errorf("save answer: %w", err)
	}
	return saved, commitExam(ctx, tx)
}
