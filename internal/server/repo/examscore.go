package repo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kibanyadev/dojo/internal/exam/score"
)

// MaxScoreTries is the failed scorings after which an attempt stays submitted for an operator (3.13).
const MaxScoreTries = 5

type scorerKey struct{}

// AsExamScorer marks ctx so the transactions begun through it set dojo.actor to exam_scorer: a test trigger keeps the
// compose API's scoring worker off attempts a test seeds by hand.
func AsExamScorer(ctx context.Context) context.Context {
	return context.WithValue(ctx, scorerKey{}, true)
}

func (s *Store) beginScoreTx(ctx context.Context) (pgx.Tx, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin: %w", err)
	}
	if ctx.Value(scorerKey{}) != nil {
		if _, err := tx.Exec(ctx, `SELECT set_config('dojo.actor', 'exam_scorer', true)`); err != nil {
			_ = tx.Rollback(context.WithoutCancel(ctx))
			return nil, fmt.Errorf("mark actor: %w", err)
		}
	}
	return tx, nil
}

// ExamScoreLease is one submitted attempt a worker task holds for 5 minutes.
type ExamScoreLease struct {
	Attempt, Learner pgtype.UUID
	Tries            int16
}

// LeaseExamScores claims up to n submitted attempts with a detached disk (R79), no provisional result and a due score_next_at (null is due),
// moving score_next_at 5 minutes on in one short transaction that holds no other lock; rows another task holds are
// skipped. Nothing is called while a row lock is held.
func (s *Store) LeaseExamScores(ctx context.Context, n int) ([]ExamScoreLease, error) {
	tx, err := s.beginScoreTx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	rows, err := tx.Query(ctx, `UPDATE exam_attempts SET score_next_at = now() + interval '5 minutes'
WHERE id IN (SELECT id FROM exam_attempts
    WHERE state = 'submitted' AND provisional_result IS NULL AND score_tries < $2
      AND EXISTS (SELECT 1 FROM teardown_jobs tj WHERE tj.attempt_id = exam_attempts.id AND tj.detached_at IS NOT NULL)
      AND (score_next_at IS NULL OR score_next_at <= now())
    ORDER BY submitted_at, id LIMIT $1 FOR UPDATE SKIP LOCKED)
RETURNING id, learner_id, score_tries`, n, MaxScoreTries)
	if err != nil {
		return nil, fmt.Errorf("lease scores: %w", err)
	}
	var out []ExamScoreLease
	for rows.Next() {
		var l ExamScoreLease
		if err := rows.Scan(&l.Attempt, &l.Learner, &l.Tries); err != nil {
			rows.Close()
			return nil, fmt.Errorf("lease scores: %w", err)
		}
		out = append(out, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("lease scores: %w", err)
	}
	return out, commitExam(ctx, tx)
}

// ReadExamScoreAttempt builds the scorer's input from the attempt's snapshot, its rubrics (through exam_rubrics, the
// only reader) and its saved answers, with plain reads and no row lock. It reports false for an attempt that is no
// longer submitted without a result. The rubrics stay in the returned value and are never logged.
func (s *Store) ReadExamScoreAttempt(ctx context.Context, l ExamScoreLease) (score.Attempt, bool, error) {
	var a score.Attempt
	var snap ExamSnapshot
	var raw, rubrics []byte
	var id, learner, role string
	err := s.pool.QueryRow(ctx, `SELECT id::text, learner_id::text, role_id::text, variant_id, submitted_at, def_snapshot, exam_rubrics(id),
    coalesce((SELECT resource_id FROM teardown_jobs tj WHERE tj.attempt_id = exam_attempts.id AND tj.detached_at IS NOT NULL
        ORDER BY tj.created_at, tj.id LIMIT 1), '')
FROM exam_attempts WHERE id = $1 AND state = 'submitted' AND provisional_result IS NULL`, l.Attempt).
		Scan(&id, &learner, &role, &a.VariantID, &a.SubmittedAt, &raw, &rubrics, &a.DiskID)
	if errors.Is(err, pgx.ErrNoRows) {
		return a, false, nil
	}
	if err != nil {
		return a, false, fmt.Errorf("read attempt: %w", err)
	}
	if err := json.Unmarshal(raw, &snap); err != nil {
		return a, false, errors.New("read attempt: unreadable snapshot")
	}
	a.ID, a.LearnerID, a.RoleID = id, learner, role
	a.PassItems = int(snap.PassItems)
	a.Bundle = score.Bundle{Key: snap.Variant.BundleKey, SHA256: snap.Variant.BundleSHA256, Bytes: int64(snap.Variant.BundleBytes)}
	var messages map[string]struct {
		Body string `json:"body"`
	}
	if len(snap.Variant.Parts) > 0 && json.Unmarshal(snap.Variant.Parts, &messages) != nil {
		return a, false, errors.New("read attempt: unreadable messages")
	}
	for _, it := range snap.Items {
		a.Items = append(a.Items, score.Item{Code: it.Code, Kind: it.Kind, Part: it.Part, Title: it.Title, Message: messages[it.Part].Body})
	}
	a.Rubrics = map[string][]score.Criterion{}
	if len(rubrics) > 0 {
		var doc map[string][]struct {
			ID       string `json:"id"`
			Text     string `json:"text"`
			Required bool   `json:"required"`
		}
		if err := json.Unmarshal(rubrics, &doc); err != nil {
			return a, false, errors.New("read attempt: unreadable rubrics")
		}
		for code, cs := range doc {
			for _, c := range cs {
				a.Rubrics[code] = append(a.Rubrics[code], score.Criterion{ID: c.ID, Text: c.Text, Required: c.Required})
			}
		}
	}
	a.Answers = map[string]string{}
	rows, err := s.pool.Query(ctx, `SELECT item_code, body FROM exam_artifacts WHERE attempt_id = $1`, l.Attempt)
	if err != nil {
		return a, false, fmt.Errorf("read answers: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var code, body string
		if err := rows.Scan(&code, &body); err != nil {
			return a, false, fmt.Errorf("read answers: %w", err)
		}
		a.Answers[code] = body
	}
	return a, true, rows.Err()
}

// FinishExamScore writes the item rows and provisional_result in one transaction, learner then attempt, guarded on the
// attempt still being submitted with no result (a void or an operator's earlier write wins). It reports whether it wrote.
func (s *Store) FinishExamScore(ctx context.Context, l ExamScoreLease, results []score.ItemResult) (bool, error) {
	tx, err := s.beginScoreTx(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	state, ok, err := lockExamAttempt(ctx, tx, l.Learner, l.Attempt)
	if err != nil || !ok || state != "submitted" {
		return false, err
	}
	var org pgtype.UUID
	var pending bool
	if err := tx.QueryRow(ctx, `SELECT org_id, provisional_result IS NULL FROM exam_attempts WHERE id = $1`, l.Attempt).Scan(&org, &pending); err != nil {
		return false, fmt.Errorf("read attempt: %w", err)
	}
	if !pending {
		return false, nil
	}
	items := map[string]bool{}
	for _, r := range results {
		if _, err := tx.Exec(ctx, `INSERT INTO exam_item_results (org_id, attempt_id, item_code, passed, rubric_result, learner_summary, internal_output)
VALUES ($1, $2, $3, $4, $5, $6, $7)`, org, l.Attempt, r.Code, r.Passed, []byte(r.RubricResult), r.LearnerSummary, r.InternalOutput); err != nil {
			return false, fmt.Errorf("item result: %w", err)
		}
		items[r.Code] = r.Passed
	}
	doc, err := json.Marshal(map[string]any{"items": items, "passed": score.Passed(results)})
	if err != nil {
		return false, fmt.Errorf("provisional result: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE exam_attempts SET provisional_result = $2, score_next_at = NULL, updated_at = now() WHERE id = $1`, l.Attempt, doc); err != nil {
		return false, fmt.Errorf("provisional result: %w", err)
	}
	return true, commitExam(ctx, tx)
}

// FailExamScore counts one failed scoring and sets the retry delay (the fifth leaves score_next_at null for an operator),
// guarded on the tries the lease read and on the attempt still waiting for a result. It reports whether it wrote.
func (s *Store) FailExamScore(ctx context.Context, l ExamScoreLease, delaySeconds float64) (bool, error) {
	tx, err := s.beginScoreTx(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	state, ok, err := lockExamAttempt(ctx, tx, l.Learner, l.Attempt)
	if err != nil || !ok || state != "submitted" {
		return false, err
	}
	tag, err := tx.Exec(ctx, `UPDATE exam_attempts SET score_tries = score_tries + 1, updated_at = now(),
    score_next_at = CASE WHEN score_tries + 1 >= $3 THEN NULL ELSE now() + make_interval(secs => $4::float8) END
WHERE id = $1 AND score_tries = $2 AND provisional_result IS NULL`, l.Attempt, l.Tries, MaxScoreTries, delaySeconds)
	if err != nil {
		return false, fmt.Errorf("score failure: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return false, nil
	}
	return true, commitExam(ctx, tx)
}

// DeferExamScore moves the retry of a scoring that must wait for an operator's switch (paused reviews) without counting
// a try, guarded on the tries the lease read and on the attempt still waiting for a result. It reports whether it wrote.
func (s *Store) DeferExamScore(ctx context.Context, l ExamScoreLease, delaySeconds float64) (bool, error) {
	tx, err := s.beginScoreTx(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	state, ok, err := lockExamAttempt(ctx, tx, l.Learner, l.Attempt)
	if err != nil || !ok || state != "submitted" {
		return false, err
	}
	tag, err := tx.Exec(ctx, `UPDATE exam_attempts SET score_next_at = now() + make_interval(secs => $3::float8), updated_at = now()
WHERE id = $1 AND score_tries = $2 AND provisional_result IS NULL`, l.Attempt, l.Tries, delaySeconds)
	if err != nil {
		return false, fmt.Errorf("score deferral: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return false, nil
	}
	return true, commitExam(ctx, tx)
}

const insertExamReviewSQL = `
INSERT INTO ai_reviews (org_id, learner_id, item_id, submit_count, model, tokens_in, tokens_out, outcome)
SELECT org_id, learner_id, $2, 1, $3, $4, $5, $6 FROM exam_attempts WHERE id = $1`

// RecordExamReview writes one ai_reviews row for an exam rubric call (item_id exam:<variant>:<item>); it never counts
// toward the daily cap and holds no text. An attempt deleted meanwhile writes nothing.
func (s *Store) RecordExamReview(ctx context.Context, attempt, item string, c ReviewCall) error {
	if _, err := s.pool.Exec(ctx, insertExamReviewSQL, attempt, item, c.Model, c.TokensIn, c.TokensOut, c.Outcome); err != nil {
		return fmt.Errorf("record exam review: %w", err)
	}
	return nil
}
