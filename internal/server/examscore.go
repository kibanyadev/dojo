package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kibanyadev/dojo/internal/exam/score"
	"github.com/kibanyadev/dojo/internal/server/repo"
)

const (
	// examScoreEvery and examScoreBatch are the worker's pass of design 3.13: every 5 seconds, 2 attempts.
	examScoreEvery = 5 * time.Second
	examScoreBatch = 2
	// examScoreTimeout bounds one Score call, well inside the 5-minute lease.
	examScoreTimeout = 2 * time.Minute
)

// examScoreDelays is the wait after the n-th failed scoring (design 3.13); the fifth failure waits for an operator.
var examScoreDelays = []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, time.Hour}

// ExamScoreStore is the worker's storage: a lease, a lock-free read, and two guarded writes.
type ExamScoreStore interface {
	LeaseExamScores(ctx context.Context, n int) ([]repo.ExamScoreLease, error)
	ReadExamScoreAttempt(ctx context.Context, l repo.ExamScoreLease) (score.Attempt, bool, error)
	FinishExamScore(ctx context.Context, l repo.ExamScoreLease, results []score.ItemResult) (bool, error)
	FailExamScore(ctx context.Context, l repo.ExamScoreLease, delaySeconds float64) (bool, error)
}

// ExamScoreWorker scores submitted attempts (design 3.13). Publication stays with the exam sweeper.
type ExamScoreWorker struct {
	Store  ExamScoreStore
	Scorer score.Scorer
}

// ParseExamScorer picks the scorer of DOJO_EXAM_SCORER (R44): standin, the default, only when DOJO_ENV is local.
// The checker arrives with M6b; an unknown value is refused.
func ParseExamScorer(get func(string) string) (score.Scorer, error) {
	switch name := strings.TrimSpace(get("DOJO_EXAM_SCORER")); name {
	case "", "standin":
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
