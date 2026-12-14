package repo

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

// ExamMail is what E2 and E3 say about a published attempt.
type ExamMail struct {
	State       string
	Result      string // passed or not_yet
	RoleTitle   string
	RoleSlug    string
	PublishedAt time.Time // zero when none
	ItemsPassed int
	PassItems   int
	RetryAfter  time.Time // zero when none
	TimeZone    string
	Items       []ExamMailItem // the snapshot's order
}

// ExamMailItem is one scored item: its title, whether it held (override applied) and what the learner reads.
type ExamMailItem struct {
	Title   string
	Passed  bool
	Summary string
}

// GetExamMail reads the attempt of the learner for E2 and E3; pgx.ErrNoRows when the pair does not exist. An item
// with no result row reads as not yet with no summary; one with no title in the snapshot is named by its code.
func (q *Queries) GetExamMail(ctx context.Context, attempt, learner pgtype.UUID) (ExamMail, error) {
	a, err := q.GetExamMailAttempt(ctx, GetExamMailAttemptParams{AttemptID: attempt, LearnerID: learner})
	if err != nil {
		return ExamMail{}, err
	}
	var snap []struct{ Code, Title string }
	if err := json.Unmarshal([]byte(a.Items), &snap); err != nil {
		return ExamMail{}, fmt.Errorf("snapshot items: %w", err)
	}
	rows, err := q.ListExamMailResults(ctx, attempt)
	if err != nil {
		return ExamMail{}, err
	}
	byCode := map[string]ListExamMailResultsRow{}
	for _, r := range rows {
		byCode[r.ItemCode] = r
	}
	m := ExamMail{State: a.State, Result: a.Result, RoleTitle: a.RoleTitle, ItemsPassed: int(a.ItemsPassed),
		PassItems: int(a.PassItems), TimeZone: a.TimeZone}
	if a.RetryAfter.Valid {
		m.RetryAfter = a.RetryAfter.Time
	}
	m.RoleSlug = a.RoleSlug
	if a.PublishedAt.Valid {
		m.PublishedAt = a.PublishedAt.Time
	}
	for _, it := range snap {
		r := byCode[it.Code]
		title := it.Title
		if title == "" {
			title = it.Code
		}
		m.Items = append(m.Items, ExamMailItem{Title: title, Passed: r.Passed, Summary: r.LearnerSummary})
	}
	return m, nil
}
