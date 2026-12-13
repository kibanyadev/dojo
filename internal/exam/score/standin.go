package score

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/kibanyadev/dojo/internal/ai"
)

// Standin is the deterministic scorer of compose and tests (R45). It reads nothing from the machine: a machine item
// passes unless an answer holds [[standin:fixes-fail]], a rubric item passes when every required criterion id is a whole
// word of its answer (the review of the AI stand-in, run through ai.Review), and [[standin:error]] in any answer makes
// Score fail.
type Standin struct{}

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
			r = Result(it.Code, !fixesFail, json.RawMessage(`{}`), "standin")
		case "rubric":
			r, err = RubricItem(ctx, ai.Standin{}, it, a.Rubrics[it.Code], a.Answers[it.Code], "standin: ", nil)
			if err != nil {
				err = fmt.Errorf("standin: %w", err)
			}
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
