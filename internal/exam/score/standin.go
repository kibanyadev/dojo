package score

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/kibanyadev/dojo/internal/ai"
	"github.com/kibanyadev/dojo/internal/exam/limits"
)

const (
	metSummary    = "Met the bar."
	notMetSummary = "Did not meet the bar yet."
)

// Standin is the deterministic scorer of compose and tests (R45). It reads nothing from the machine: a machine item
// passes unless an answer holds [[standin:fixes-fail]], a rubric item passes when every required criterion id is a whole
// word of its answer (the review of the AI stand-in, run through ai.Review), and [[standin:error]] in any answer makes
// Score fail.
type Standin struct{}

type criterionDoc struct {
	ID       string `json:"id"`
	Met      bool   `json:"met"`
	Evidence string `json:"evidence"`
}

// Score implements Scorer.
func (Standin) Score(ctx context.Context, a Attempt) ([]ItemResult, error) {
	fixesFail := false
	for _, body := range a.Answers {
		if strings.Contains(body, "[[standin:error]]") {
			return nil, errors.New("standin: forced error")
		}
		fixesFail = fixesFail || strings.Contains(body, "[[standin:fixes-fail]]")
	}
	out := make([]ItemResult, 0, len(a.Items))
	for _, it := range a.Items {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var r ItemResult
		var err error
		switch it.Kind {
		case "machine":
			r = result(it.Code, !fixesFail, json.RawMessage(`{}`), "standin")
		case "rubric":
			r, err = standinRubric(ctx, it, a.Rubrics[it.Code], a.Answers[it.Code])
		default:
			err = fmt.Errorf("standin: item kind %q", it.Kind)
		}
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

func result(code string, passed bool, rubric json.RawMessage, internal string) ItemResult {
	summary := notMetSummary
	if passed {
		summary = metSummary
	}
	return ItemResult{Code: code, Passed: passed, RubricResult: rubric, LearnerSummary: summary, InternalOutput: internal}
}

func standinRubric(ctx context.Context, it Item, rubric []Criterion, body string) (ItemResult, error) {
	if len(rubric) == 0 {
		return ItemResult{}, errors.New("standin: rubric item has no rubric")
	}
	docs := make([]criterionDoc, 0, len(rubric))
	found := []string{}
	passed := true
	var rev ai.Result
	if strings.TrimSpace(body) != "" {
		req := ai.Request{Prompt: it.Title, Body: body, MaxInputTokens: limits.ExamReviewInputTokens, MaxOutputTokens: limits.ExamReviewOutputTokens}
		for _, c := range rubric {
			req.Rubric = append(req.Rubric, ai.Criterion{ID: c.ID, Text: c.Text})
		}
		var err error
		rev, _, err = ai.Review(ctx, ai.Standin{}, req)
		switch {
		case errors.Is(err, ai.ErrInputTooLarge):
			// Deterministic: retrying cannot help, so the item fails instead of the whole Score.
			rev = ai.Result{}
		case err != nil:
			return ItemResult{}, fmt.Errorf("standin: review: %w", err)
		}
	}
	for i, c := range rubric {
		d := criterionDoc{ID: c.ID}
		if rev.Criteria != nil {
			d.Met, d.Evidence = rev.Criteria[i].Met, rev.Criteria[i].Evidence
		}
		if d.Met {
			found = append(found, c.ID)
		}
		passed = passed && (d.Met || !c.Required)
		docs = append(docs, d)
	}
	raw, err := json.Marshal(struct {
		Criteria []criterionDoc `json:"criteria"`
	}{docs})
	if err != nil {
		return ItemResult{}, err
	}
	return result(it.Code, passed, raw, "standin: "+strings.Join(found, ",")), nil
}
