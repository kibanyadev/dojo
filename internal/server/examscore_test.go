package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kibanyadev/dojo/internal/ai"
	"github.com/kibanyadev/dojo/internal/catalog"
	"github.com/kibanyadev/dojo/internal/exam/score"
	"github.com/kibanyadev/dojo/internal/server/repo"
)

type fakeScoreStore struct {
	leases   []repo.ExamScoreLease
	attempt  score.Attempt
	missing  bool
	finished [][]score.ItemResult
	failed   []float64
	deferred []float64
	readErr  error
	plan     repo.ExamDefendPlan
	planErr  error
	opened   [][]string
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

func (f *fakeScoreStore) DeferExamScore(_ context.Context, _ repo.ExamScoreLease, d float64) (bool, error) {
	f.deferred = append(f.deferred, d)
	return true, nil
}

func (f *fakeScoreStore) ReadExamDefendPlan(context.Context, repo.ExamScoreLease) (repo.ExamDefendPlan, error) {
	return f.plan, f.planErr
}
func (f *fakeScoreStore) OpenExamDefend(_ context.Context, _ repo.ExamScoreLease, q []string) (bool, error) {
	f.opened = append(f.opened, q)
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

func TestExamScoreWorkerPausedReviewsWaitWithoutCountingATry(t *testing.T) {
	st := &fakeScoreStore{leases: []repo.ExamScoreLease{{Tries: 2}}, attempt: scoreAttempt()}
	w := &ExamScoreWorker{Store: st, Scorer: stubScorer{err: fmt.Errorf("scoring: %w", ai.ErrReviewsPaused)}}
	if n, err := w.Tick(context.Background()); err != nil || n != 0 {
		t.Fatalf("tick: %d %v", n, err)
	}
	if len(st.failed) != 0 || len(st.finished) != 0 || len(st.deferred) != 1 || st.deferred[0] != (15*time.Minute).Seconds() {
		t.Fatalf("failed %v finished %d deferred %v", st.failed, len(st.finished), st.deferred)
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
	checker := &CheckerScorer{}
	for _, tc := range []struct {
		name string
		env  map[string]string
		want score.Scorer
		msg  string
	}{
		{"default is the checker", map[string]string{"DOJO_ENV": "pre"}, checker, ""},
		{"default in local is the checker", map[string]string{"DOJO_ENV": "local"}, checker, ""},
		{"checker named", map[string]string{"DOJO_ENV": "pro", "DOJO_EXAM_SCORER": " checker "}, checker, ""},
		{"standin in local", map[string]string{"DOJO_ENV": "local", "DOJO_EXAM_SCORER": " standin "}, score.Standin{}, ""},
		{"standin outside local", map[string]string{"DOJO_ENV": "pre", "DOJO_EXAM_SCORER": "standin"}, nil, "needs DOJO_ENV=local"},
		{"standin with no env", map[string]string{"DOJO_EXAM_SCORER": "standin"}, nil, "needs DOJO_ENV=local"},
		{"unknown", map[string]string{"DOJO_ENV": "local", "DOJO_EXAM_SCORER": "bedrock"}, nil, "not available"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := ParseExamScorer(env(tc.env), checker)
			if tc.msg == "" && (err != nil || s != tc.want) || tc.msg != "" && (err == nil || !strings.Contains(err.Error(), tc.msg)) {
				t.Fatalf("got %v %v", s, err)
			}
		})
	}
}

type fakeDefendDisks struct {
	answer string
	err    error
	calls  []string
}

func (f *fakeDefendDisks) CheckDisk(_ context.Context, id string, spec []byte) ([]byte, error) {
	f.calls = append(f.calls, id+" "+string(spec))
	return []byte(f.answer), f.err
}

type fakeObjectBundles struct {
	data []byte
	err  error
}

func (f fakeObjectBundles) Get(context.Context, string, int64) ([]byte, error) { return f.data, f.err }

var authoredDefend = []string{"Authored one?", "Authored two?", "Authored three?"}

// defendFixture is the fixture variant's real bundle (watch on printer.conf, notes.conf and spool.d) and a store holding a pending plan.
func defendFixture(t *testing.T) (*fakeScoreStore, fakeObjectBundles) {
	t.Helper()
	b, err := catalog.BuildExamBundle(os.DirFS("../catalog/testdata/catalog"), "support-l1/day-01")
	if err != nil {
		t.Fatal(err)
	}
	plan := repo.ExamDefendPlan{Pending: true, DiskID: "disk-1", Authored: authoredDefend,
		Bundle: repo.ExamBundleRef{Key: b.Key(), SHA256: b.SHA256, Bytes: int64(len(b.Data))}}
	return &fakeScoreStore{leases: []repo.ExamScoreLease{{}}, attempt: scoreAttempt(), plan: plan}, fakeObjectBundles{data: b.Data}
}

const defendDiff = `{"version":1,"results":[],"changes":[{"path":"/etc/exam-fixture/printer.conf","kind":"changed","from":1,"to":2}],"duration_ms":3}`

func TestExamScoreWorkerWritesDefendFromTheDiff(t *testing.T) {
	st, bundles := defendFixture(t)
	disks := &fakeDefendDisks{answer: defendDiff}
	w := &ExamScoreWorker{Store: st, Scorer: stubScorer{res: goodResults()}, Runner: disks, Bundles: bundles}
	if n, err := w.Tick(context.Background()); err != nil || n != 1 {
		t.Fatalf("tick: %d %v", n, err)
	}
	want := [][]string{{"Why did you change /etc/exam-fixture/printer.conf (lines 1 to 2)?", "Authored one?", "Authored two?"}}
	if !reflect.DeepEqual(st.opened, want) {
		t.Fatalf("questions %q, want %q", st.opened, want)
	}
	if len(disks.calls) != 1 || !strings.HasPrefix(disks.calls[0], "disk-1 ") || strings.Contains(disks.calls[0], `"checks":null`) || strings.Contains(disks.calls[0], "queue-ready") {
		t.Fatalf("check request %v", disks.calls)
	}
}

func TestExamScoreWorkerDefendNamesEachChangedWatchPath(t *testing.T) {
	st, bundles := defendFixture(t)
	diff := `{"version":1,"results":[],"changes":[{"path":"/etc/exam-fixture/printer.conf","kind":"changed","from":1,"to":1},` +
		`{"path":"/etc/exam-fixture/notes.conf","kind":"changed","from":2,"to":2},{"path":"/etc/exam-fixture/spool.d/queue","kind":"changed","from":1,"to":1}],"duration_ms":3}`
	w := &ExamScoreWorker{Store: st, Scorer: stubScorer{res: goodResults()}, Runner: &fakeDefendDisks{answer: diff}, Bundles: bundles}
	if _, err := w.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := [][]string{{"Why did you change /etc/exam-fixture/printer.conf (line 1)?", "Why did you change /etc/exam-fixture/notes.conf (line 2)?", "Why did you change /etc/exam-fixture/spool.d/queue (line 1)?"}}
	if !reflect.DeepEqual(st.opened, want) {
		t.Fatalf("questions %q, want %q", st.opened, want)
	}
}

func TestExamScoreWorkerDefendEmptyDiffGivesTheAuthoredThree(t *testing.T) {
	st, bundles := defendFixture(t)
	w := &ExamScoreWorker{Store: st, Scorer: stubScorer{res: goodResults()}, Runner: &fakeDefendDisks{answer: `{"version":1,"results":[],"changes":[],"duration_ms":1}`}, Bundles: bundles}
	if _, err := w.Tick(context.Background()); err != nil || !reflect.DeepEqual(st.opened, [][]string{authoredDefend}) {
		t.Fatalf("opened %q, %v", st.opened, err)
	}
}

func TestExamScoreWorkerDefendFailuresLeaveItToTheSweeper(t *testing.T) {
	for name, tc := range map[string]struct {
		disks   *fakeDefendDisks
		noRun   bool
		bundles func(fakeObjectBundles) fakeObjectBundles
	}{
		"runner error":     {disks: &fakeDefendDisks{err: errors.New("down")}},
		"no runner":        {noRun: true},
		"answer not valid": {disks: &fakeDefendDisks{answer: `{"version":1,"results":[],"changes":[{"path":"/etc/other","kind":"added"}],"duration_ms":1}`}},
		"bundle error":     {disks: &fakeDefendDisks{}, bundles: func(fakeObjectBundles) fakeObjectBundles { return fakeObjectBundles{err: errors.New("gone")} }},
		"bundle corrupt":   {disks: &fakeDefendDisks{}, bundles: func(b fakeObjectBundles) fakeObjectBundles { b.data = b.data[:len(b.data)-1]; return b }},
	} {
		t.Run(name, func(t *testing.T) {
			st, bundles := defendFixture(t)
			if tc.bundles != nil {
				bundles = tc.bundles(bundles)
			}
			w := &ExamScoreWorker{Store: st, Scorer: stubScorer{res: goodResults()}, Bundles: bundles}
			if !tc.noRun {
				w.Runner = tc.disks
			}
			if n, err := w.Tick(context.Background()); err != nil || n != 1 || len(st.opened) != 0 {
				t.Fatalf("tick %d %v, opened %q: the score must still be written and no question invented", n, err, st.opened)
			}
		})
	}
}

func TestExamScoreWorkerDefendNeedsABundleAndADisk(t *testing.T) {
	st, bundles := defendFixture(t)
	w := &ExamScoreWorker{Store: st, Runner: &fakeDefendDisks{answer: defendDiff}, Bundles: bundles}
	for name, edit := range map[string]func(*repo.ExamDefendPlan){
		"no bundle": func(p *repo.ExamDefendPlan) { p.Bundle.Key = "" },
		"no disk":   func(p *repo.ExamDefendPlan) { p.DiskID = "" },
	} {
		plan := st.plan
		edit(&plan)
		if _, err := w.defendQuestions(context.Background(), plan); err == nil {
			t.Errorf("%s: questions were written", name)
		}
	}
}

func TestExamScoreWorkerSkipsDefendWhenNotPending(t *testing.T) {
	st, bundles := defendFixture(t)
	st.plan.Pending = false
	disks := &fakeDefendDisks{answer: defendDiff}
	w := &ExamScoreWorker{Store: st, Scorer: stubScorer{res: goodResults()}, Runner: disks, Bundles: bundles}
	if n, err := w.Tick(context.Background()); err != nil || n != 1 || len(disks.calls) != 0 || len(st.opened) != 0 {
		t.Fatalf("tick %d %v, calls %v", n, err, disks.calls)
	}
}
