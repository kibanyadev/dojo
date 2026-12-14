package server

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/kibanyadev/dojo/internal/ai"
	"github.com/kibanyadev/dojo/internal/catalog"
	"github.com/kibanyadev/dojo/internal/exam/score"
	"github.com/kibanyadev/dojo/internal/server/repo"
)

type fakeExamReviews struct{ rows []string }

func (f *fakeExamReviews) RecordExamReview(_ context.Context, attempt, item string, c repo.ReviewCall) error {
	f.rows = append(f.rows, attempt+"|"+item+"|"+c.Outcome)
	return nil
}

const (
	checkerAllPass = `{"version":1,"results":[{"id":"queue-ready","passed":true,"reason":"ok"},{"id":"conf-perms","passed":true,"reason":"ok"},{"id":"spool-kept","passed":true,"reason":"ok"}],"changes":[],"duration_ms":5}`
	checkerOneFail = `{"version":1,"results":[{"id":"queue-ready","passed":true,"reason":"ok"},{"id":"conf-perms","passed":false,"reason":"wrong_mode"},{"id":"spool-kept","passed":true,"reason":"ok"}],"changes":[],"duration_ms":5}`
)

func checkerFixture(t *testing.T, answer string) (*CheckerScorer, *fakeDefendDisks, *fakeExamReviews, score.Attempt) {
	t.Helper()
	b, err := catalog.BuildExamBundle(os.DirFS("../catalog/testdata/catalog"), "support-l1/day-01")
	if err != nil {
		t.Fatal(err)
	}
	disks, rec := &fakeDefendDisks{answer: answer}, &fakeExamReviews{}
	c := &CheckerScorer{Runner: disks, Bundles: fakeObjectBundles{data: b.Data}, Adapter: ai.Standin{}, Reviews: rec,
		Enabled: func(context.Context) (bool, error) { return true, nil }}
	a := score.Attempt{ID: "att-1", VariantID: "support-l1/day-01", DiskID: "disk-1",
		Bundle:  score.Bundle{Key: b.Key(), SHA256: b.SHA256, Bytes: int64(len(b.Data))},
		Items:   []score.Item{{Code: "fixes", Kind: "machine", Title: "Fixes"}, {Code: "reply", Kind: "rubric", Title: "Reply", Message: "The printer on floor 2"}},
		Rubrics: map[string][]score.Criterion{"reply": {{ID: "cause", Text: "Names the cause", Required: true}, {ID: "tone", Text: "Polite", Required: false}}},
		Answers: map[string]string{"reply": "The cause was the queue."}}
	return c, disks, rec, a
}

func TestCheckerScoresTheMachineItemFromTheDisk(t *testing.T) {
	c, disks, _, a := checkerFixture(t, checkerAllPass)
	rs, err := c.Score(context.Background(), a)
	if err != nil || len(rs) != 2 {
		t.Fatalf("score: %v %+v", err, rs)
	}
	m := rs[0]
	wantOut := `{"id":"queue-ready","label":"The printer queue is no longer stuck","passed":true,"reason":"ok"}` + "\n" +
		`{"id":"conf-perms","label":"printer.conf kept its owner and mode","passed":true,"reason":"ok"}` + "\n" +
		`{"id":"spool-kept","label":"The spool directory kept its queue file","passed":true,"reason":"ok"}`
	if !m.Passed || m.LearnerSummary != "Every fix held on the machine." || m.InternalOutput != wantOut || string(m.RubricResult) != "{}" {
		t.Fatalf("machine item: %+v", m)
	}
	if len(disks.calls) != 1 || !strings.HasPrefix(disks.calls[0], "disk-1 ") || strings.Contains(disks.calls[0], "stuck") {
		t.Fatalf("check request: %v", disks.calls)
	}
}

func TestCheckerMachineItemFailsWhenOneCheckFails(t *testing.T) {
	c, _, _, a := checkerFixture(t, checkerOneFail)
	rs, err := c.Score(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	m := rs[0]
	if m.Passed || m.LearnerSummary != "Some fixes did not hold on the machine." || !strings.Contains(m.InternalOutput, `"passed":false,"reason":"wrong_mode"`) {
		t.Fatalf("machine item: %+v", m)
	}
}

func TestCheckerRubricItemKeepsTextAndRequiredAndRecordsTheCall(t *testing.T) {
	c, _, rec, a := checkerFixture(t, checkerAllPass)
	rs, err := c.Score(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	if !rs[1].Passed || !strings.Contains(string(rs[1].RubricResult), `{"id":"cause","text":"Names the cause","required":true,"met":true`) {
		t.Fatalf("rubric item: %+v %s", rs[1], rs[1].RubricResult)
	}
	if len(rec.rows) != 1 || rec.rows[0] != "att-1|exam:support-l1/day-01:reply|ok" {
		t.Fatalf("recorded: %v", rec.rows)
	}
}

func TestCheckerPausedAnswersErrReviewsPausedBeforeAnyCall(t *testing.T) {
	c, disks, rec, a := checkerFixture(t, checkerAllPass)
	c.Enabled = func(context.Context) (bool, error) { return false, nil }
	if _, err := c.Score(context.Background(), a); !errors.Is(err, ai.ErrReviewsPaused) {
		t.Fatalf("err %v", err)
	}
	if len(disks.calls) != 0 || len(rec.rows) != 0 {
		t.Fatalf("a paused score called the runner or the adapter: %v %v", disks.calls, rec.rows)
	}
	a.Answers = map[string]string{}
	if _, err := c.Score(context.Background(), a); err != nil {
		t.Fatalf("with no answer to review nothing is paused: %v", err)
	}
}

func TestCheckerFailsTheWholeScore(t *testing.T) {
	for name, edit := range map[string]func(*CheckerScorer, *fakeDefendDisks, *score.Attempt){
		"disk gone":        func(_ *CheckerScorer, d *fakeDefendDisks, _ *score.Attempt) { d.err = errors.New("404 not found") },
		"checker refused":  func(_ *CheckerScorer, d *fakeDefendDisks, _ *score.Attempt) { d.answer = `{"version":1}` },
		"no disk recorded": func(_ *CheckerScorer, _ *fakeDefendDisks, a *score.Attempt) { a.DiskID = "" },
		"no runner":        func(c *CheckerScorer, _ *fakeDefendDisks, _ *score.Attempt) { c.Runner = nil },
		"flag unreadable": func(c *CheckerScorer, _ *fakeDefendDisks, _ *score.Attempt) {
			c.Enabled = func(context.Context) (bool, error) { return false, errors.New("db") }
		},
		"item without checks": func(_ *CheckerScorer, _ *fakeDefendDisks, a *score.Attempt) {
			a.Items = append(a.Items, score.Item{Code: "other", Kind: "machine"})
		},
	} {
		t.Run(name, func(t *testing.T) {
			c, d, _, a := checkerFixture(t, checkerAllPass)
			edit(c, d, &a)
			if rs, err := c.Score(context.Background(), a); err == nil || errors.Is(err, ai.ErrReviewsPaused) || rs != nil {
				t.Fatalf("got %+v, %v", rs, err)
			}
		})
	}
}

func TestCheckerRecordsAnInvalidReplyAndFails(t *testing.T) {
	c, _, rec, a := checkerFixture(t, checkerAllPass)
	c.Adapter = badAdapter{}
	if _, err := c.Score(context.Background(), a); !errors.Is(err, ai.ErrInvalidReply) {
		t.Fatalf("err %v", err)
	}
	if len(rec.rows) != 1 || !strings.HasSuffix(rec.rows[0], "|invalid") {
		t.Fatalf("recorded: %v", rec.rows)
	}
}

type promptAdapter struct{ prompts []string }

func (p *promptAdapter) Review(ctx context.Context, req ai.Request) (ai.RawReply, error) {
	p.prompts = append(p.prompts, req.Prompt)
	return ai.Standin{}.Review(ctx, req)
}

func TestCheckerReviewPromptIsThePartMessage(t *testing.T) {
	c, _, _, a := checkerFixture(t, checkerAllPass)
	pa := &promptAdapter{}
	c.Adapter = pa
	a.Items = []score.Item{{Code: "reply", Kind: "rubric", Part: "ticket", Title: "Reply", Message: "The printer on floor 2"},
		{Code: "brief", Kind: "rubric", Part: "brief", Title: "Brief", Message: "A vague brief"}}
	a.Rubrics["brief"] = []score.Criterion{{ID: "scope", Text: "States the scope", Required: true}}
	a.Answers["brief"] = "The scope is one page."
	if _, err := c.Score(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	if len(pa.prompts) != 2 || pa.prompts[0] != "The printer on floor 2" || pa.prompts[1] != "A vague brief" {
		t.Fatalf("prompts: %q", pa.prompts)
	}
}

func TestCheckerReadsTheFlagBeforeEachRubricCall(t *testing.T) {
	c, _, rec, a := checkerFixture(t, checkerAllPass)
	pa := &promptAdapter{}
	c.Adapter = pa
	a.Items = append(a.Items, score.Item{Code: "brief", Kind: "rubric", Part: "brief", Message: "A vague brief"})
	a.Rubrics["brief"] = []score.Criterion{{ID: "scope", Text: "States the scope", Required: true}}
	a.Answers["brief"] = "The scope is one page."
	reads := 0
	c.Enabled = func(context.Context) (bool, error) { reads++; return reads < 3, nil }
	if _, err := c.Score(context.Background(), a); !errors.Is(err, ai.ErrReviewsPaused) {
		t.Fatalf("err %v", err)
	}
	if len(pa.prompts) != 1 || len(rec.rows) != 1 {
		t.Fatalf("a pause taken during the check must stop further calls: %q %v", pa.prompts, rec.rows)
	}
}

func TestCheckerFailsOnADuplicateOrUnknownCheckID(t *testing.T) {
	dup := `{"version":1,"results":[{"id":"queue-ready","passed":true,"reason":"ok"},{"id":"queue-ready","passed":true,"reason":"ok"},{"id":"conf-perms","passed":true,"reason":"ok"},{"id":"spool-kept","passed":true,"reason":"ok"}],"changes":[],"duration_ms":5}`
	unknown := `{"version":1,"results":[{"id":"queue-ready","passed":true,"reason":"ok"},{"id":"conf-perms","passed":true,"reason":"ok"},{"id":"nope","passed":true,"reason":"ok"}],"changes":[],"duration_ms":5}`
	for name, answer := range map[string]string{"duplicate id": dup, "unknown id": unknown} {
		t.Run(name, func(t *testing.T) {
			c, _, rec, a := checkerFixture(t, answer)
			if rs, err := c.Score(context.Background(), a); err == nil || rs != nil {
				t.Fatalf("got %+v, %v", rs, err)
			}
			if len(rec.rows) != 0 {
				t.Fatalf("a failed check must not reach the adapter: %v", rec.rows)
			}
		})
	}
}

type badAdapter struct{}

func (badAdapter) Review(context.Context, ai.Request) (ai.RawReply, error) {
	return ai.RawReply{Text: "not json", Model: "m", TokensIn: 5, TokensOut: 2}, nil
}

func TestCheckerRefusesARubricItemWithNoPartMessage(t *testing.T) {
	c, _, _, a := checkerFixture(t, checkerAllPass)
	a.Items[1].Message = " "
	if _, err := c.Score(context.Background(), a); err == nil || !strings.Contains(err.Error(), "no part message") {
		t.Fatalf("err %v", err)
	}
}
