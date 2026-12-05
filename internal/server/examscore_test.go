package server

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kibanyadev/dojo/internal/exam/score"
	"github.com/kibanyadev/dojo/internal/server/repo"
)

type fakeScoreStore struct {
	leases   []repo.ExamScoreLease
	attempt  score.Attempt
	missing  bool
	finished [][]score.ItemResult
	failed   []float64
	readErr  error
}

func (f *fakeScoreStore) LeaseExamScores(context.Context, int) ([]repo.ExamScoreLease, error) {
	return f.leases, nil
}
func (f *fakeScoreStore) ReadExamScoreAttempt(context.Context, repo.ExamScoreLease) (score.Attempt, bool, error) {
	return f.attempt, !f.missing, f.readErr
}
func (f *fakeScoreStore) FinishExamScore(_ context.Context, _ repo.ExamScoreLease, rs []score.ItemResult) (bool, error) {
	f.finished = append(f.finished, rs)
	return true, nil
}
func (f *fakeScoreStore) FailExamScore(_ context.Context, _ repo.ExamScoreLease, d float64) (bool, error) {
	f.failed = append(f.failed, d)
	return true, nil
}

type stubScorer struct {
	res []score.ItemResult
	err error
}

func (s stubScorer) Score(context.Context, score.Attempt) ([]score.ItemResult, error) {
	return s.res, s.err
}

func scoreAttempt() score.Attempt {
	return score.Attempt{Items: []score.Item{{Code: "fixes", Kind: "machine"}, {Code: "reply", Kind: "rubric"}}}
}

func goodResults() []score.ItemResult {
	return []score.ItemResult{{Code: "fixes", LearnerSummary: "x"}, {Code: "reply", LearnerSummary: "x"}}
}

func TestExamScoreWorkerWritesAScore(t *testing.T) {
	st := &fakeScoreStore{leases: []repo.ExamScoreLease{{}}, attempt: scoreAttempt()}
	w := &ExamScoreWorker{Store: st, Scorer: stubScorer{res: goodResults()}}
	if n, err := w.Tick(context.Background()); err != nil || n != 1 || len(st.finished) != 1 || len(st.failed) != 0 {
		t.Fatalf("tick: %d %v %+v", n, err, st)
	}
}

func TestExamScoreWorkerFailures(t *testing.T) {
	for _, tc := range []struct {
		name  string
		tries int16
		res   []score.ItemResult
		err   error
		want  time.Duration
	}{
		{"scorer error", 0, nil, errors.New("down"), time.Minute},
		{"second failure", 1, nil, errors.New("down"), 5 * time.Minute},
		{"fourth failure", 3, nil, errors.New("down"), time.Hour},
		{"fifth failure waits for an operator", 4, nil, errors.New("down"), 0},
		{"wrong items", 0, []score.ItemResult{{Code: "fixes", LearnerSummary: "x"}}, nil, time.Minute},
		{"reordered items", 0, []score.ItemResult{{Code: "reply", LearnerSummary: "x"}, {Code: "fixes", LearnerSummary: "x"}}, nil, time.Minute},
		{"empty summary", 0, []score.ItemResult{{Code: "fixes"}, {Code: "reply", LearnerSummary: "x"}}, nil, time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := &fakeScoreStore{leases: []repo.ExamScoreLease{{Tries: tc.tries}}, attempt: scoreAttempt()}
			w := &ExamScoreWorker{Store: st, Scorer: stubScorer{res: tc.res, err: tc.err}}
			if _, err := w.Tick(context.Background()); err != nil {
				t.Fatal(err)
			}
			if len(st.finished) != 0 || len(st.failed) != 1 || st.failed[0] != tc.want.Seconds() {
				t.Fatalf("finished %d failed %v", len(st.finished), st.failed)
			}
		})
	}
}

func TestExamScoreWorkerSkipsAGoneAttempt(t *testing.T) {
	st := &fakeScoreStore{leases: []repo.ExamScoreLease{{}}, missing: true}
	w := &ExamScoreWorker{Store: st, Scorer: stubScorer{err: errors.New("must not be called")}}
	if n, err := w.Tick(context.Background()); err != nil || n != 0 || len(st.failed) != 0 || len(st.finished) != 0 {
		t.Fatalf("tick: %d %v %+v", n, err, st)
	}
}

func TestExamScoreWorkerStopsOnCancel(t *testing.T) {
	st := &fakeScoreStore{leases: []repo.ExamScoreLease{{}}, attempt: scoreAttempt()}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	w := &ExamScoreWorker{Store: st, Scorer: stubScorer{res: goodResults()}}
	if _, err := w.Tick(ctx); err == nil || len(st.finished) != 0 || len(st.failed) != 0 {
		t.Fatalf("a canceled tick writes nothing: %v %+v", err, st)
	}
}

func TestParseExamScorer(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	for _, tc := range []struct {
		name string
		env  map[string]string
		ok   bool
		msg  string
	}{
		{"default in local", map[string]string{"DOJO_ENV": "local"}, true, ""},
		{"standin in local", map[string]string{"DOJO_ENV": "local", "DOJO_EXAM_SCORER": " standin "}, true, ""},
		{"standin outside local", map[string]string{"DOJO_ENV": "pre"}, false, "needs DOJO_ENV=local"},
		{"standin with no env", map[string]string{}, false, "needs DOJO_ENV=local"},
		{"unknown", map[string]string{"DOJO_ENV": "local", "DOJO_EXAM_SCORER": "checker"}, false, "not available"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := ParseExamScorer(env(tc.env))
			if tc.ok != (err == nil) || (tc.ok && s == nil) || (!tc.ok && !strings.Contains(err.Error(), tc.msg)) {
				t.Fatalf("got %v %v", s, err)
			}
		})
	}
}
