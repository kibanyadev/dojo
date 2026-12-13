package repo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kibanyadev/dojo/internal/exam/checks"
)

// ExamDefendPlan is what the scoring worker needs to write an attempt's defend questions from its disk (R81): the
// detached disk, the bundle the snapshot names and the variant's authored questions.
type ExamDefendPlan struct {
	Pending  bool // submitted with defend_opened_at null
	DiskID   string
	Bundle   ExamBundleRef
	Authored []string
}

// ReadExamDefendPlan reads the plan of a leased attempt with plain reads and no row lock. Pending is false when the
// attempt is no longer submitted or its questions exist.
func (s *Store) ReadExamDefendPlan(ctx context.Context, l ExamScoreLease) (ExamDefendPlan, error) {
	var p ExamDefendPlan
	var authored []byte
	err := s.pool.QueryRow(ctx, `SELECT coalesce((SELECT resource_id FROM teardown_jobs tj WHERE tj.attempt_id = a.id AND tj.detached_at IS NOT NULL
        ORDER BY tj.created_at, tj.id LIMIT 1), ''),
    coalesce(a.def_snapshot->'variant'->>'bundle_key', ''), coalesce(a.def_snapshot->'variant'->>'bundle_sha256', ''),
    coalesce((a.def_snapshot->'variant'->>'bundle_bytes')::bigint, 0), coalesce(a.def_snapshot->'variant'->'defend', '[]'::jsonb)
FROM exam_attempts a WHERE a.id = $1 AND a.state = 'submitted' AND a.defend_opened_at IS NULL`, l.Attempt).
		Scan(&p.DiskID, &p.Bundle.Key, &p.Bundle.SHA256, &p.Bundle.Bytes, &authored)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, nil
	}
	if err != nil {
		return p, fmt.Errorf("read defend plan: %w", err)
	}
	p.Pending = true
	if err := json.Unmarshal(authored, &p.Authored); err != nil {
		p.Authored = nil
	}
	return p, nil
}

// OpenExamDefend writes the three questions and defend_opened_at in one transaction, learner then attempt, guarded on
// the attempt being submitted with defend_opened_at null (a sweeper fallback or a void wins). It reports whether it wrote.
func (s *Store) OpenExamDefend(ctx context.Context, l ExamScoreLease, questions []string) (bool, error) {
	tx, err := s.beginScoreTx(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	state, ok, err := lockExamAttempt(ctx, tx, l.Learner, l.Attempt)
	if err != nil || !ok || state != "submitted" {
		return false, err
	}
	if wrote, err := openDefend(ctx, tx, l.Learner, l.Attempt, questions, ""); err != nil || !wrote {
		return false, err
	}
	return true, commitExam(ctx, tx)
}

// OpenExamDefendDue is the sweeper's fallback of step 5: an attempt still without questions 2 minutes after submit gets
// the variant's authored three. It reports false when the guard no longer held.
func (s *Store) OpenExamDefendDue(ctx context.Context, d ExamDue) (bool, error) {
	tx, err := s.beginExamTx(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	state, ok, err := lockExamAttempt(ctx, tx, d.Learner, d.Attempt)
	if err != nil || !ok || state != "submitted" {
		return false, err
	}
	var raw []byte
	err = tx.QueryRow(ctx, `SELECT coalesce(def_snapshot->'variant'->'defend', '[]'::jsonb) FROM exam_attempts
WHERE id = $1 AND defend_opened_at IS NULL AND submitted_at + `+defendFallback+` <= clock_timestamp()`, d.Attempt).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read authored defend: %w", err)
	}
	var authored []string
	if err := json.Unmarshal(raw, &authored); err != nil {
		authored = nil
	}
	if wrote, err := openDefend(ctx, tx, d.Learner, d.Attempt, checks.DefendQuestions(nil, nil, authored), defendFallback); err != nil || !wrote {
		return false, err
	}
	return true, commitExam(ctx, tx)
}

// defendFallback is how long the diff has to arrive after submit before the authored questions are written (R81).
const defendFallback = "interval '2 minutes'"

// openDefend sets defend_opened_at and writes the three questions inside tx, which holds the learner and attempt locks.
// age, when set, is the wait after submit the row must have passed.
func openDefend(ctx context.Context, tx pgx.Tx, learner, attempt pgtype.UUID, questions []string, age string) (bool, error) {
	cond := ""
	if age != "" {
		cond = " AND submitted_at + " + age + " <= clock_timestamp()"
	}
	tag, err := tx.Exec(ctx, `UPDATE exam_attempts SET defend_opened_at = clock_timestamp(), updated_at = now()
WHERE id = $1 AND state = 'submitted' AND defend_opened_at IS NULL`+cond, attempt)
	if err != nil {
		return false, fmt.Errorf("open defend: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return false, nil
	}
	if _, err := tx.Exec(ctx, `INSERT INTO exam_defense (org_id, attempt_id, position, question)
SELECT a.org_id, a.id, n, ($2::text[])[n] FROM exam_attempts a, generate_series(1, 3) n WHERE a.id = $1
ON CONFLICT (attempt_id, position) DO NOTHING`, attempt, questions); err != nil {
		return false, fmt.Errorf("write defend: %w", err)
	}
	return true, notifyExam(ctx, tx, learner, attempt, "submitted")
}
