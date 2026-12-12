//go:build integration

package server_test

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/kibanyadev/dojo/internal/exam/score"
	"github.com/kibanyadev/dojo/internal/server"
	"github.com/kibanyadev/dojo/internal/server/repo"
)

// The scoring worker (design 3.13, PR 15) against the real database: the lease, the writes through dojo_api's grants,
// the failure path, the guards and the lock order. The worker runs in the test process under its own application name;
// the quiet trigger keeps the compose API's worker out of the guard fixtures.

const scoreRubrics = `{"reply":[{"id":"cause","text":"Names the cause","required":true},{"id":"tone","text":"Polite","required":false}],` +
	`"brief":[{"id":"scope","text":"States the scope","required":true}]}`

// scoreSeed makes a submitted attempt of the fixture learner with the given answers and its rubrics.
func scoreSeed(t *testing.T, l string, answers map[string]string) string {
	t.Helper()
	egReset(t, l)
	id := egAttempt(t, l, egRun, "'running', now() - interval '2 hours', now() + interval '1 hour', "+snap)
	asOwner(t, "INSERT INTO exam_attempt_rubrics (attempt_id, rubrics) VALUES ('"+id+"', '"+scoreRubrics+"'::jsonb) ON CONFLICT (attempt_id) DO UPDATE SET rubrics = EXCLUDED.rubrics")
	for code, body := range answers {
		asOwner(t, "INSERT INTO exam_artifacts (org_id, attempt_id, item_code, body) SELECT org_id, id, '"+code+"', '"+body+"' FROM exam_attempts WHERE id = '"+id+"'")
	}
	asOwner(t, "UPDATE exam_attempts SET state = 'submitted', submitted_at = now(), submit_reason = 'learner' WHERE id = '"+id+"'")
	detachedDisk(t, id)
	return id
}

func scoreWorker(t *testing.T, sc score.Scorer) (*server.ExamScoreWorker, *repo.Store) {
	t.Helper()
	store, err := repo.Open(context.Background(), apiDBURL(t)+"&application_name=pr15-score")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	return &server.ExamScoreWorker{Store: store, Scorer: sc}, store
}

func scoreTick(t *testing.T, w *server.ExamScoreWorker, want int) {
	t.Helper()
	if n, err := w.Tick(context.Background()); err != nil || n != want {
		t.Fatalf("tick wrote %d, want %d: %v", n, want, err)
	}
}

func TestExamScoreWorkerScoresAndTheSweeperPublishes(t *testing.T) {
	l := guardsFixture(t)
	was := dbq(t, "SELECT value FROM system_flags WHERE key = 'pass_review_required'")
	t.Cleanup(func() {
		asOwner(t, "UPDATE system_flags SET value = '"+was+"'::jsonb WHERE key = 'pass_review_required'")
	})
	asOwner(t, "UPDATE system_flags SET value = 'false'::jsonb WHERE key = 'pass_review_required'")
	id := scoreSeed(t, l, map[string]string{"reply": "The cause was the queue.\nSorry", "brief": "nothing useful here"})
	w, _ := scoreWorker(t, score.Standin{})
	scoreTick(t, w, 1)
	scoreTick(t, w, 0)
	if got := dbq(t, "SELECT string_agg(item_code||':'||passed||':'||learner_summary, ',' ORDER BY item_code) FROM exam_item_results WHERE attempt_id = '"+id+"'"); got !=
		"brief:false:Did not meet the bar yet.,fixes:true:Met the bar.,reply:true:Met the bar." {
		t.Fatalf("item rows: %s", got)
	}
	if got := dbq(t, "SELECT state||'|'||provisional_result::text||'|'||score_tries||'|'||(score_next_at IS NULL)||'|'||(defend_closed_at IS NULL) FROM exam_attempts WHERE id = '"+id+"'"); got !=
		`submitted|{"items": {"brief": false, "fixes": true, "reply": true}, "passed": 2}|0|true|true` {
		t.Fatalf("attempt: %s", got)
	}
	if got := dbq(t, "SELECT rubric_result->'criteria'->0->>'evidence'||'|'||internal_output FROM exam_item_results WHERE attempt_id = '"+id+"' AND item_code = 'reply'"); got != "The cause was the queue.|standin: cause" {
		t.Fatalf("reply detail: %s", got)
	}
	if got := dbq(t, "SELECT count(*) FROM exam_attempts WHERE id = '"+id+"' AND state <> 'submitted'"); got != "0" {
		t.Fatalf("the worker moved the attempt: %s", got)
	}

	asOwner(t, "UPDATE exam_attempts SET defend_closed_at = now() WHERE id = '"+id+"'")
	s, _ := sweeperWith(t, &accessRunner{})
	if res := sweep(t, s); res.Published != 1 {
		t.Fatalf("sweep: %+v", res)
	}
	if got := dbq(t, "SELECT state||'|'||result||'|'||items_passed FROM exam_attempts WHERE id = '"+id+"'"); got != "published|passed|2" {
		t.Fatalf("published: %s", got)
	}
}

func TestExamScoreLease(t *testing.T) {
	l := guardsFixture(t)
	id := scoreSeed(t, l, nil)
	_, store := scoreWorker(t, score.Standin{})
	ctx := context.Background()
	lease := func() []repo.ExamScoreLease {
		t.Helper()
		got, err := store.LeaseExamScores(ctx, 5)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := lease(); len(got) != 1 {
		t.Fatalf("null score_next_at is due: %d", len(got))
	}
	if got := dbq(t, "SELECT round(extract(epoch FROM score_next_at - now()) / 60) FROM exam_attempts WHERE id = '"+id+"'"); got != "5" {
		t.Fatalf("lease wait: %s", got)
	}
	if got := lease(); len(got) != 0 {
		t.Fatalf("leased twice: %d", len(got))
	}
	for name, set := range map[string]string{
		"capped":  "score_next_at = now() - interval '1 minute', score_tries = 5",
		"result":  "score_next_at = now() - interval '1 minute', provisional_result = '{}'::jsonb",
		"retried": "score_next_at = now() + interval '1 minute'",
	} {
		asOwner(t, "UPDATE exam_attempts SET score_tries = 0, provisional_result = NULL, score_next_at = NULL WHERE id = '"+id+"'")
		asOwner(t, "UPDATE exam_attempts SET "+set+" WHERE id = '"+id+"'")
		if got := lease(); len(got) != 0 {
			t.Fatalf("%s: leased", name)
		}
	}
	asOwner(t, "UPDATE exam_attempts SET score_tries = 2, provisional_result = NULL, score_next_at = now() - interval '1 second' WHERE id = '"+id+"'")
	if got := lease(); len(got) != 1 || got[0].Tries != 2 {
		t.Fatalf("a due retry: %+v", got)
	}
	asOwner(t, "UPDATE exam_attempts SET score_next_at = NULL, state = 'grade_pending' WHERE id = '"+id+"'")
	if got := lease(); len(got) != 0 {
		t.Fatal("only a submitted attempt is leased")
	}
}

func TestExamScoreFailureBacksOffAndStops(t *testing.T) {
	l := guardsFixture(t)
	id := scoreSeed(t, l, map[string]string{"reply": "cause [[standin:error]]"})
	w, _ := scoreWorker(t, score.Standin{})
	due := func() {
		asOwner(t, "UPDATE exam_attempts SET score_next_at = now() - interval '1 second' WHERE id = '"+id+"'")
	}
	for i, want := range []string{"1|1", "2|5", "3|15", "4|60"} {
		scoreTick(t, w, 0)
		got := dbq(t, "SELECT score_tries||'|'||round(extract(epoch FROM score_next_at - now()) / 60) FROM exam_attempts WHERE id = '"+id+"'")
		if got != want {
			t.Fatalf("failure %d: %s want %s", i+1, got, want)
		}
		scoreTick(t, w, 0)
		if after := dbq(t, "SELECT score_tries FROM exam_attempts WHERE id = '"+id+"'"); after != strings.SplitN(want, "|", 2)[0] {
			t.Fatalf("a waiting attempt was counted again: %s", after)
		}
		due()
	}
	scoreTick(t, w, 0)
	if got := dbq(t, "SELECT state||'|'||score_tries||'|'||(score_next_at IS NULL)||'|'||(provisional_result IS NULL) FROM exam_attempts WHERE id = '"+id+"'"); got != "submitted|5|true|true" {
		t.Fatalf("after the fifth failure: %s", got)
	}
	asOwner(t, "UPDATE exam_attempts SET score_next_at = now() - interval '1 day' WHERE id = '"+id+"'")
	scoreTick(t, w, 0)
	if got := dbq(t, "SELECT score_tries FROM exam_attempts WHERE id = '"+id+"'"); got != "5" {
		t.Fatalf("an attempt past the cap was leased: %s", got)
	}
	if got := dbq(t, "SELECT count(*) FROM exam_item_results WHERE attempt_id = '"+id+"'"); got != "0" {
		t.Fatalf("a failed scoring wrote rows: %s", got)
	}
}

func TestExamScoreWritesAreGuarded(t *testing.T) {
	l := guardsFixture(t)
	id := scoreSeed(t, l, map[string]string{"reply": "cause"})
	_, store := scoreWorker(t, score.Standin{})
	ctx := context.Background()
	leases, err := store.LeaseExamScores(ctx, 1)
	if err != nil || len(leases) != 1 {
		t.Fatalf("lease: %v %v", leases, err)
	}
	a, ok, err := store.ReadExamScoreAttempt(ctx, leases[0])
	if err != nil || !ok || len(a.Items) != 3 || a.PassItems != 2 || len(a.Rubrics["reply"]) != 2 || !a.Rubrics["reply"][0].Required || a.Answers["reply"] != "cause" {
		t.Fatalf("read: %+v %v %v", a, ok, err)
	}
	rs, err := score.Standin{}.Score(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	asOwner(t, "UPDATE exam_attempts SET state = 'voided', voided_at = now(), access = 'closed' WHERE id = '"+id+"'")
	if wrote, err := store.FinishExamScore(ctx, leases[0], rs); err != nil || wrote {
		t.Fatalf("a voided attempt was written: %v %v", wrote, err)
	}
	if wrote, err := store.FailExamScore(ctx, leases[0], 60); err != nil || wrote {
		t.Fatalf("a voided attempt was counted: %v %v", wrote, err)
	}
	if _, ok, err := store.ReadExamScoreAttempt(ctx, leases[0]); err != nil || ok {
		t.Fatalf("a voided attempt was read: %v %v", ok, err)
	}
	if got := dbq(t, "SELECT count(*) FROM exam_item_results WHERE attempt_id = '"+id+"'"); got != "0" {
		t.Fatalf("rows: %s", got)
	}

	id = scoreSeed(t, l, nil)
	leases, _ = store.LeaseExamScores(ctx, 1)
	asOwner(t, "UPDATE exam_attempts SET provisional_result = '{}'::jsonb WHERE id = '"+id+"'")
	if wrote, err := store.FinishExamScore(ctx, leases[0], rs); err != nil || wrote {
		t.Fatalf("an attempt with a result was written again: %v %v", wrote, err)
	}
	if got := dbq(t, "SELECT count(*) FROM exam_item_results WHERE attempt_id = '"+id+"'"); got != "0" {
		t.Fatalf("rows: %s", got)
	}
}

// lockProbe is a scorer that tries to take the learner and the attempt rows without waiting while Score runs: it
// succeeds only when the worker holds no lock during the call (issue #361).
type lockProbe struct {
	t              *testing.T
	attempt, learn string
	inner          score.Scorer
	probed         bool
}

func (p *lockProbe) Score(ctx context.Context, a score.Attempt) ([]score.ItemResult, error) {
	conn, err := pgx.Connect(ctx, apiDBURL(p.t)+"&application_name=pr15-probe")
	if err != nil {
		return nil, err
	}
	defer conn.Close(ctx)
	tx, err := conn.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SELECT 1 FROM learners WHERE id = $1 FOR UPDATE NOWAIT", p.learn); err != nil {
		p.t.Errorf("the worker held the learner row during Score: %v", err)
	}
	if _, err := tx.Exec(ctx, "SELECT 1 FROM exam_attempts WHERE id = $1 FOR UPDATE NOWAIT", p.attempt); err != nil {
		p.t.Errorf("the worker held the attempt row during Score: %v", err)
	}
	p.probed = true
	return p.inner.Score(ctx, a)
}

func TestExamScoreHoldsNoLockWhileScoring(t *testing.T) {
	l := guardsFixture(t)
	id := scoreSeed(t, l, map[string]string{"reply": "cause"})
	p := &lockProbe{t: t, attempt: id, learn: l, inner: score.Standin{}}
	w, _ := scoreWorker(t, p)
	scoreTick(t, w, 1)
	if !p.probed {
		t.Fatal("the scorer was never called")
	}
}

func TestExamScoreWorkerIsQuietInTests(t *testing.T) {
	l := guardsFixture(t)
	scoreSeed(t, l, nil)
	store, err := repo.Open(context.Background(), apiDBURL(t)+"&application_name=dojo-api")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.LeaseExamScores(repo.AsExamScorer(context.Background()), 1); err == nil || !strings.Contains(err.Error(), "it_quiet_exam") {
		t.Fatalf("the compose worker leased a seeded attempt: %v", err)
	}
	if got := dbq(t, "SELECT count(*) FROM exam_attempts WHERE score_next_at IS NOT NULL"); got != "0" {
		t.Fatalf("score_next_at moved: %s", got)
	}
}
