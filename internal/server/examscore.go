package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kibanyadev/dojo/internal/ai"
	"github.com/kibanyadev/dojo/internal/exam/checks"
	"github.com/kibanyadev/dojo/internal/exam/score"
	"github.com/kibanyadev/dojo/internal/server/repo"
)

const (
	// examScoreEvery and examScoreBatch are the worker's pass of design 3.13: every 5 seconds, 2 attempts.
	examScoreEvery = 5 * time.Second
	examScoreBatch = 2
	// examScoreTimeout bounds one Score call, well inside the 5-minute lease.
	examScoreTimeout = 2 * time.Minute
	// examDefendTimeout bounds the defend step (bundle read and disk check), inside the sweeper's 2-minute fallback.
	examDefendTimeout = 90 * time.Second
)

// examPausedDelay is the wait while reviews are paused; it counts no try (R80).
const examPausedDelay = 15 * time.Minute

// examScoreDelays is the wait after the n-th failed scoring (design 3.13); the fifth failure waits for an operator.
var examScoreDelays = []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, time.Hour}

// ExamScoreStore is the worker's storage: a lease, a lock-free read, and two guarded writes.
type ExamScoreStore interface {
	LeaseExamScores(ctx context.Context, n int) ([]repo.ExamScoreLease, error)
	ReadExamScoreAttempt(ctx context.Context, l repo.ExamScoreLease) (score.Attempt, bool, error)
	FinishExamScore(ctx context.Context, l repo.ExamScoreLease, results []score.ItemResult) (bool, error)
	FailExamScore(ctx context.Context, l repo.ExamScoreLease, delaySeconds float64) (bool, error)
	DeferExamScore(ctx context.Context, l repo.ExamScoreLease, delaySeconds float64) (bool, error)
	ReadExamDefendPlan(ctx context.Context, l repo.ExamScoreLease) (repo.ExamDefendPlan, error)
	OpenExamDefend(ctx context.Context, l repo.ExamScoreLease, questions []string) (bool, error)
}

// DiskChecker is the runner call the defend step makes on a detached disk (R81).
type DiskChecker interface {
	CheckDisk(ctx context.Context, id string, spec []byte) ([]byte, error)
}

// ExamScoreWorker scores submitted attempts (design 3.13). Publication stays with the exam sweeper.
type ExamScoreWorker struct {
	Store  ExamScoreStore
	Scorer score.Scorer
	// Runner and Bundles feed the defend step; without them it leaves the questions to the sweeper's fallback.
	Runner  DiskChecker
	Bundles BundleSource
}

// ParseExamScorer picks the scorer of DOJO_EXAM_SCORER (R44, R79): checker, the default, which is the one given, or
// standin, only when DOJO_ENV is local. An unknown value is refused.
func ParseExamScorer(get func(string) string, checker *CheckerScorer) (score.Scorer, error) {
	switch name := strings.TrimSpace(get("DOJO_EXAM_SCORER")); name {
	case "", "checker":
		return checker, nil
	case "standin":
		if get("DOJO_ENV") != "local" {
			return nil, errors.New("DOJO_EXAM_SCORER standin needs DOJO_ENV=local")
		}
		return score.Standin{}, nil
	default:
		return nil, fmt.Errorf("DOJO_EXAM_SCORER %q is not available", name)
	}
}

// RunExamScoreWorker ticks until ctx ends; a failed tick is logged and the next one tries again.
func RunExamScoreWorker(ctx context.Context, w *ExamScoreWorker) {
	t := time.NewTicker(examScoreEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if _, err := w.Tick(ctx); err != nil && ctx.Err() == nil {
			slog.Error("exam score tick failed", "error", err)
		}
	}
}

// Tick leases a batch and scores each attempt once, outside every row lock. It returns how many scores it wrote; a counted failure is not one.
func (w *ExamScoreWorker) Tick(ctx context.Context) (int, error) {
	leases, err := w.Store.LeaseExamScores(repo.AsExamScorer(ctx), examScoreBatch)
	if err != nil {
		return 0, err
	}
	wrote := 0
	for _, l := range leases {
		if ctx.Err() != nil {
			return wrote, ctx.Err()
		}
		ok, err := w.one(repo.AsExamScorer(ctx), l)
		if err != nil {
			var pg *pgconn.PgError
			if errors.As(err, &pg) {
				slog.Error("exam score not saved", "code", pg.Code)
			} else {
				slog.Error("exam score not saved")
			}
			continue
		}
		if ok {
			wrote++
		}
	}
	return wrote, nil
}

func (w *ExamScoreWorker) one(ctx context.Context, l repo.ExamScoreLease) (bool, error) {
	w.openDefend(ctx, l)
	a, found, err := w.Store.ReadExamScoreAttempt(ctx, l)
	if err != nil || !found {
		return false, err
	}
	callCtx, cancel := context.WithTimeout(ctx, examScoreTimeout)
	defer cancel()
	results, err := w.Scorer.Score(callCtx, a)
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if err == nil {
		err = checkExamResults(a, results)
	}
	if errors.Is(err, ai.ErrReviewsPaused) {
		slog.Info("exam scoring waits for the paused reviews")
		_, err := w.Store.DeferExamScore(ctx, l, examPausedDelay.Seconds())
		return false, err
	}
	if err != nil {
		slog.Warn("exam scoring failed", "tries", l.Tries+1)
		_, err := w.Store.FailExamScore(ctx, l, examScoreDelay(l.Tries))
		return false, err
	}
	return w.Store.FinishExamScore(ctx, l, results)
}

// examScoreDelay is the wait after a failure that leaves tries failures behind it; zero once the cap is reached.
func examScoreDelay(tries int16) float64 {
	if int(tries) >= len(examScoreDelays) {
		return 0
	}
	return examScoreDelays[tries].Seconds()
}

// checkExamResults refuses a scorer that answered for other items than the attempt's, so a bad scorer is a failed
// scoring and never a half-written result.
func checkExamResults(a score.Attempt, rs []score.ItemResult) error {
	if len(rs) != len(a.Items) {
		return errors.New("scorer returned the wrong items")
	}
	for i, it := range a.Items {
		if rs[i].Code != it.Code || rs[i].LearnerSummary == "" {
			return errors.New("scorer returned the wrong items")
		}
	}
	return nil
}

// openDefend is the worker's first step (R81): while defend_opened_at is null, ask the checker for the changes of the
// variant's watch paths and write the questions from them. A failure is logged and left to the sweeper's fallback.
func (w *ExamScoreWorker) openDefend(ctx context.Context, l repo.ExamScoreLease) {
	plan, err := w.Store.ReadExamDefendPlan(ctx, l)
	if err == nil && plan.Pending {
		var questions []string
		if questions, err = w.defendQuestions(ctx, plan); err == nil {
			_, err = w.Store.OpenExamDefend(ctx, l, questions)
		}
	}
	if err != nil && ctx.Err() == nil {
		slog.Warn("exam defend questions not written from the disk", "error", err)
	}
}

func (w *ExamScoreWorker) defendQuestions(ctx context.Context, p repo.ExamDefendPlan) ([]string, error) {
	if w.Runner == nil || w.Bundles == nil {
		return nil, errors.New("no runner to read the disk")
	}
	if p.Bundle.Key == "" || p.DiskID == "" {
		return nil, errors.New("the attempt names no bundle or disk")
	}
	ctx, cancel := context.WithTimeout(ctx, examDefendTimeout)
	defer cancel()
	opened, err := openExamBundle(ctx, w.Bundles, p.Bundle.Key, p.Bundle.SHA256, p.Bundle.Bytes)
	if err != nil {
		return nil, err
	}
	raw, ok := opened.File("checks/" + checks.FileName)
	if !ok {
		return checks.DefendQuestions(nil, nil, p.Authored), nil
	}
	file, err := checks.ParseBundled(checks.FileName, raw)
	if err != nil {
		return nil, err
	}
	if len(file.Watch) == 0 {
		return checks.DefendQuestions(nil, nil, p.Authored), nil
	}
	rawBase, _ := opened.File("checks/" + checks.BaselineName)
	baseline, err := checks.ParseBaseline(checks.BaselineName, rawBase, file.Watch)
	if err != nil {
		return nil, err
	}
	req := checks.Request{Version: checks.Version, Checks: []checks.Check{}, Watch: file.Watch, Baseline: baseline}
	spec, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("check request: %w", err)
	}
	out, err := w.Runner.CheckDisk(ctx, p.DiskID, spec)
	if err != nil {
		return nil, fmt.Errorf("check disk: %w", err)
	}
	ans, err := checks.ParseAnswer(out, &req)
	if err != nil {
		return nil, err
	}
	return checks.DefendQuestions(ans.Changes, file.Watch, p.Authored), nil
}
