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
	// MetSummary and NotMetSummary are the learner's line of a rubric item (and of the stand-in's machine item).
	MetSummary    = "Met the bar."
	NotMetSummary = "Did not meet the bar yet."
)

// CriterionDoc is one entry of a rubric item's rubric_result; Text and Required are copied from the attempt's rubric.
type CriterionDoc struct {
	ID       string `json:"id"`
	Text     string `json:"text"`
	Required bool   `json:"required"`
	Met      bool   `json:"met"`
	Evidence string `json:"evidence"`
}

// Call is told about each adapter call a rubric review made, with its outcome (ok, invalid or error).
type Call func(u ai.Usage, outcome string)

// RubricItem scores one rubric item through the review adapter under the exam caps (R80). An empty answer makes no
// call and fails the item, as does an answer over the input cap (retrying cannot help); any other failure fails the
// whole Score. The item passes when every required criterion is met.
func RubricItem(ctx context.Context, ad ai.Adapter, it Item, rubric []Criterion, body, internalPrefix string, rec Call) (ItemResult, error) {
	if len(rubric) == 0 {
		return ItemResult{}, errors.New("rubric item has no rubric")
	}
	var rev ai.Result
	if strings.TrimSpace(body) != "" {
		req := ai.Request{Prompt: it.Message, Body: body, MaxInputTokens: limits.ExamReviewInputTokens, MaxOutputTokens: limits.ExamReviewOutputTokens}
		for _, c := range rubric {
			req.Rubric = append(req.Rubric, ai.Criterion{ID: c.ID, Text: c.Text})
		}
		var usage ai.Usage
		var err error
		rev, usage, err = ai.Review(ctx, ad, req)
		switch {
		case errors.Is(err, ai.ErrInputTooLarge):
			rev = ai.Result{}
		case err != nil:
			if rec != nil {
				rec(usage, outcomeOf(err))
			}
			return ItemResult{}, fmt.Errorf("review: %w", err)
		default:
			if rec != nil {
				rec(usage, "ok")
			}
		}
	}
	docs := make([]CriterionDoc, 0, len(rubric))
	found := []string{}
	passed := true
	for i, c := range rubric {
		d := CriterionDoc{ID: c.ID, Text: c.Text, Required: c.Required}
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
		Criteria []CriterionDoc `json:"criteria"`
	}{docs})
	if err != nil {
		return ItemResult{}, err
	}
	return Result(it.Code, passed, raw, internalPrefix+strings.Join(found, ",")), nil
}

func outcomeOf(err error) string {
	if errors.Is(err, ai.ErrInvalidReply) {
		return "invalid"
	}
	return "error"
}

// Result is an item's result with the learner's line for its outcome.
func Result(code string, passed bool, rubric json.RawMessage, internal string) ItemResult {
	summary := NotMetSummary
	if passed {
		summary = MetSummary
	}
	return ItemResult{Code: code, Passed: passed, RubricResult: rubric, LearnerSummary: summary, InternalOutput: internal}
}
