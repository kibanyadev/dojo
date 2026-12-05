package repo

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgtype"
)

// ExamResult is a published attempt's result as the learner reads it: the learner summary of each item only, never
// the rubric result, the internal output or an override note.
type ExamResult struct {
	Result      string
	ItemsPassed int32
	PassItems   int32
	PublishedAt pgtype.Timestamptz
	RetryAfter  pgtype.Timestamptz
	Items       []ExamResultItem
}

// ExamResultItem is one item of the snapshot with its outcome (an operator's override counts, as in publish_attempt).
type ExamResultItem struct {
	Code, Title, Summary string
	Passed               bool
}

// examResult returns nil when the attempt has no result (voided between the two reads).
func (s *Store) examResult(ctx context.Context, attempt pgtype.UUID) (*ExamResult, error) {
	res := &ExamResult{Items: []ExamResultItem{}}
	var result *string
	err := s.pool.QueryRow(ctx, `SELECT result, coalesce(items_passed, 0), coalesce((def_snapshot->>'pass_items')::int, 0), published_at, retry_after
FROM exam_attempts WHERE id = $1`, attempt).Scan(&result, &res.ItemsPassed, &res.PassItems, &res.PublishedAt, &res.RetryAfter)
	if err != nil {
		return nil, fmt.Errorf("exam result: %w", err)
	}
	if result == nil {
		return nil, nil
	}
	res.Result = *result
	rows, err := s.pool.Query(ctx, `SELECT e.item->>'code', coalesce(e.item->>'title', ''), coalesce(r.override_passed, r.passed, false), coalesce(r.learner_summary, '')
FROM exam_attempts a
CROSS JOIN LATERAL jsonb_array_elements(a.def_snapshot->'items') WITH ORDINALITY AS e(item, n)
LEFT JOIN exam_item_results r ON r.attempt_id = a.id AND r.item_code = e.item->>'code'
WHERE a.id = $1 ORDER BY e.n`, attempt)
	if err != nil {
		return nil, fmt.Errorf("exam result items: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var it ExamResultItem
		if err := rows.Scan(&it.Code, &it.Title, &it.Passed, &it.Summary); err != nil {
			return nil, fmt.Errorf("scan result item: %w", err)
		}
		res.Items = append(res.Items, it)
	}
	return res, rows.Err()
}
