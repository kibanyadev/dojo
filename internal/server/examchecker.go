package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/kibanyadev/dojo/internal/ai"
	"github.com/kibanyadev/dojo/internal/catalog"
	"github.com/kibanyadev/dojo/internal/exam/checks"
	"github.com/kibanyadev/dojo/internal/exam/score"
	"github.com/kibanyadev/dojo/internal/server/repo"
)

const (
	machineMetSummary    = "Every fix held on the machine."
	machineNotMetSummary = "Some fixes did not hold on the machine."
)

// ExamReviewRecorder writes the ai_reviews row of an exam rubric call (R80).
type ExamReviewRecorder interface {
	RecordExamReview(ctx context.Context, attempt, item string, c repo.ReviewCall) error
}

// CheckerScorer is the M6b scorer (R79): machine items through the runner's check on the attempt's evidence disk,
// rubric items through the review adapter under the exam caps. Any failure fails the whole Score.
type CheckerScorer struct {
	Runner  DiskChecker
	Bundles BundleSource
	Adapter ai.Adapter
	// Enabled reads ai_reviews_enabled; while false, Score answers ai.ErrReviewsPaused.
	Enabled func(context.Context) (bool, error)
	Reviews ExamReviewRecorder
}

// Score implements score.Scorer.
func (c *CheckerScorer) Score(ctx context.Context, a score.Attempt) ([]score.ItemResult, error) {
	if err := c.reviewsOpen(ctx, a); err != nil {
		return nil, err
	}
	machine, err := c.machineResults(ctx, a)
	if err != nil {
		return nil, err
	}
	out := make([]score.ItemResult, 0, len(a.Items))
	for _, it := range a.Items {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		switch it.Kind {
		case "machine":
			out = append(out, machine[it.Code])
		case "rubric":
			r, err := c.rubric(ctx, a, it)
			if err != nil {
				return nil, err
			}
			out = append(out, r)
		default:
			return nil, fmt.Errorf("item kind %q", it.Kind)
		}
	}
	return out, nil
}

// reviewsOpen refuses while reviews are paused and some rubric item would reach the adapter.
func (c *CheckerScorer) reviewsOpen(ctx context.Context, a score.Attempt) error {
	for _, it := range a.Items {
		if it.Kind == "rubric" && strings.TrimSpace(a.Answers[it.Code]) != "" {
			return c.readFlag(ctx)
		}
	}
	return nil
}

func (c *CheckerScorer) readFlag(ctx context.Context) error {
	on, err := c.Enabled(ctx)
	if err != nil {
		return fmt.Errorf("read ai_reviews_enabled: %w", err)
	}
	if !on {
		return ai.ErrReviewsPaused
	}
	return nil
}

func (c *CheckerScorer) rubric(ctx context.Context, a score.Attempt, it score.Item) (score.ItemResult, error) {
	if strings.TrimSpace(a.Answers[it.Code]) != "" {
		if strings.TrimSpace(it.Message) == "" {
			return score.ItemResult{}, fmt.Errorf("rubric item %s has no part message", it.Code)
		}
		if err := c.readFlag(ctx); err != nil {
			return score.ItemResult{}, err
		}
	}
	itemID := "exam:" + a.VariantID + ":" + it.Code
	rec := func(u ai.Usage, outcome string) {
		call := callOf(u, outcome)
		if err := c.Reviews.RecordExamReview(context.WithoutCancel(ctx), a.ID, itemID, *call); err != nil {
			slog.Error("exam review call not recorded", "item", itemID)
		}
	}
	return score.RubricItem(ctx, c.Adapter, it, a.Rubrics[it.Code], a.Answers[it.Code], "met: ", rec)
}

// machineResults runs the bundle's checks once on the disk and groups them by item. It does nothing for an exam with no
// machine item.
func (c *CheckerScorer) machineResults(ctx context.Context, a score.Attempt) (map[string]score.ItemResult, error) {
	items := map[string]bool{}
	for _, it := range a.Items {
		if it.Kind == "machine" {
			items[it.Code] = true
		}
	}
	if len(items) == 0 {
		return nil, nil
	}
	if c.Runner == nil || c.Bundles == nil || a.DiskID == "" || a.Bundle.Key == "" {
		return nil, errors.New("no disk to check")
	}
	ctx, cancel := context.WithTimeout(ctx, examDefendTimeout)
	defer cancel()
	opened, err := openExamBundle(ctx, c.Bundles, a.Bundle.Key, a.Bundle.SHA256, a.Bundle.Bytes)
	if err != nil {
		return nil, err
	}
	raw, ok := opened.File("checks/" + checks.FileName)
	if !ok {
		return nil, errors.New("exam bundle holds no checks")
	}
	file, err := checks.ParseBundled(checks.FileName, raw)
	if err != nil {
		return nil, err
	}
	req := checks.Request{Version: checks.Version, Checks: file.Checks, Watch: []string{}, Baseline: checks.Baseline{}}
	spec, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("check request: %w", err)
	}
	body, err := c.Runner.CheckDisk(ctx, a.DiskID, spec)
	if err != nil {
		return nil, fmt.Errorf("check disk: %w", err)
	}
	ans, err := checks.ParseAnswer(body, &req)
	if err != nil {
		return nil, err
	}
	got := map[string]checks.Result{}
	for _, r := range ans.Results {
		got[r.ID] = r
	}
	type line struct {
		ID     string `json:"id"`
		Label  string `json:"label"`
		Passed bool   `json:"passed"`
		Reason string `json:"reason"`
	}
	lines := map[string][]string{}
	passed := map[string]bool{}
	for code := range items {
		passed[code] = true
	}
	for _, ck := range file.Checks {
		if !items[ck.Item] {
			continue
		}
		r := got[ck.ID]
		l, _ := json.Marshal(line{ID: ck.ID, Label: ck.Label, Passed: r.Passed, Reason: r.Reason}) // plain fields: cannot fail
		lines[ck.Item] = append(lines[ck.Item], string(l))
		passed[ck.Item] = passed[ck.Item] && r.Passed
	}
	out := map[string]score.ItemResult{}
	for code := range items {
		if len(lines[code]) == 0 {
			return nil, fmt.Errorf("machine item %q has no check", code)
		}
		summary := machineNotMetSummary
		if passed[code] {
			summary = machineMetSummary
		}
		out[code] = score.ItemResult{Code: code, Passed: passed[code], RubricResult: json.RawMessage(`{}`), LearnerSummary: summary,
			InternalOutput: strings.Join(lines[code], "\n")}
	}
	return out, nil
}

// openExamBundle reads a bundle from the object store and opens it, checking its size and hash against the snapshot (R67).
func openExamBundle(ctx context.Context, src BundleSource, key, sha string, size int64) (*catalog.Opened, error) {
	data, err := src.Get(ctx, key, size)
	if err != nil {
		return nil, fmt.Errorf("read bundle: %w", err)
	}
	if int64(len(data)) != size {
		return nil, errors.New("exam bundle is not the size its snapshot recorded")
	}
	opened, err := catalog.ReadExamBundle(data, sha)
	if err != nil {
		return nil, fmt.Errorf("read bundle: %w", err)
	}
	return opened, nil
}
