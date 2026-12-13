//go:build integration

package server_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/kibanyadev/dojo/internal/ai"
	"github.com/kibanyadev/dojo/internal/catalog"
	"github.com/kibanyadev/dojo/internal/exam/score"
	"github.com/kibanyadev/dojo/internal/runnerapi"
	"github.com/kibanyadev/dojo/internal/server"
)

// The checker scorer (design 3.14, PR 14, R79, R80): machine items on a real checker and a real disk, the 404 retry, the
// paused path and the exam rows of ai_reviews against the real database.

func (c curlRunner) Setup(_ context.Context, id string, script []byte) (runnerapi.ExecResult, error) {
	body, _ := json.Marshal(map[string]string{"script": base64.StdEncoding.EncodeToString(script)})
	code, out := c.call("POST", "/v1/machines/"+id+"/setup", string(body))
	var res runnerapi.ExecResult
	if code != 200 {
		return res, fmt.Errorf("setup: %d %s", code, out)
	}
	return res, json.Unmarshal([]byte(out), &res)
}

func (c curlRunner) Detach(_ context.Context, id string) (runnerapi.Disk, error) {
	code, out := c.call("POST", "/v1/machines/"+id+"/detach", "")
	var d struct {
		runnerapi.Disk
	}
	if code != 200 {
		return d.Disk, fmt.Errorf("detach: %d %s", code, out)
	}
	return d.Disk, json.Unmarshal([]byte(out), &d)
}

func (c curlRunner) CheckDisk(_ context.Context, id string, spec []byte) ([]byte, error) {
	code, out := c.call("POST", "/v1/disks/"+id+"/check", string(spec))
	if code != 200 {
		return nil, fmt.Errorf("check disk: %d %s", code, out)
	}
	return []byte(out), nil
}

const checkerAllPassAnswer = `{"version":1,"results":[{"id":"queue-ready","passed":true,"reason":"ok"},{"id":"conf-perms","passed":true,"reason":"ok"},{"id":"spool-kept","passed":true,"reason":"ok"}],"changes":[],"duration_ms":5}`

func checkerWorker(t *testing.T, disks server.DiskChecker, bundles server.BundleSource) *server.ExamScoreWorker {
	t.Helper()
	w, store := scoreWorker(t, nil)
	w.Scorer = &server.CheckerScorer{Runner: disks, Bundles: bundles, Adapter: ai.Standin{}, Reviews: store,
		Enabled: server.NewReviewsEnabled(store.Queries(), 0)}
	return w
}

// promptRecorder keeps the prompt of each review by the rubric's first criterion's item: reply or brief.
type promptRecorder struct{ prompts map[string]string }

func (p *promptRecorder) Review(ctx context.Context, req ai.Request) (ai.RawReply, error) {
	if p.prompts == nil {
		p.prompts = map[string]string{}
	}
	item := "reply"
	if len(req.Rubric) > 0 && req.Rubric[0].ID == "scope" {
		item = "brief"
	}
	p.prompts[item] = req.Prompt
	return ai.Standin{}.Review(ctx, req)
}

func setReviewsEnabled(t *testing.T, on bool) {
	t.Helper()
	asOwner(t, fmt.Sprintf("UPDATE system_flags SET value = '%t'::jsonb WHERE key = 'ai_reviews_enabled'", on))
	t.Cleanup(func() { asOwner(t, "UPDATE system_flags SET value = 'true'::jsonb WHERE key = 'ai_reviews_enabled'") })
}

// A disk the runner does not have answers 404: the whole Score fails and counts one try; nothing is written.
func TestExamCheckerMissingDiskIsRetried(t *testing.T) {
	l := guardsFixture(t)
	id, bundles := scoreSeedWithBundle(t, l)
	asOwner(t, "UPDATE teardown_jobs SET resource_id = '"+uuid.NewString()+"' WHERE attempt_id = '"+id+"'")
	w := checkerWorker(t, curlRunner{t: t}, bundles)
	scoreTick(t, w, 0)
	if got := dbq(t, "SELECT score_tries||'|'||(provisional_result IS NULL)||'|'||(score_next_at > now() + interval '30 seconds') FROM exam_attempts WHERE id = '"+id+"'"); got != "1|true|true" {
		t.Fatalf("after a 404: %s", got)
	}
	if got := dbq(t, "SELECT count(*) FROM exam_item_results WHERE attempt_id = '"+id+"'"); got != "0" {
		t.Fatalf("item rows after a failed score: %s", got)
	}
}

// While ai_reviews_enabled is off the score waits 15 minutes and counts no try, and no call is made.
func TestExamCheckerPausedReviewsWaitWithoutATry(t *testing.T) {
	l := guardsFixture(t)
	id, bundles := scoreSeedWithBundleAnswers(t, l, map[string]string{"reply": "the cause"})
	asOwner(t, "DELETE FROM ai_reviews")
	setReviewsEnabled(t, false)
	disks := &diffDisks{answer: checkerAllPassAnswer}
	w := checkerWorker(t, disks, bundles)
	scoreTick(t, w, 0)
	if got := dbq(t, "SELECT score_tries||'|'||(provisional_result IS NULL)||'|'||(score_next_at BETWEEN now() + interval '14 minutes' AND now() + interval '16 minutes') FROM exam_attempts WHERE id = '"+id+"'"); got != "0|true|true" {
		t.Fatalf("paused: %s", got)
	}
	if got := dbq(t, "SELECT count(*) FROM ai_reviews"); got != "0" {
		t.Fatalf("calls while paused: %s", got)
	}
}

// Exam rubric calls are recorded in ai_reviews under exam:<variant>:<item> and never count toward the daily cap.
func TestExamCheckerScoresAndRecordsExamReviews(t *testing.T) {
	l := guardsFixture(t)
	id, bundles := scoreSeedWithBundleAnswers(t, l, map[string]string{"reply": "The cause was the queue.", "brief": "The scope is one page."})
	asOwner(t, "DELETE FROM ai_reviews")
	setReviewsEnabled(t, true)
	w := checkerWorker(t, &diffDisks{answer: checkerAllPassAnswer}, bundles)
	pa := &promptRecorder{}
	w.Scorer.(*server.CheckerScorer).Adapter = pa
	scoreTick(t, w, 1)
	if len(pa.prompts) != 2 || pa.prompts["reply"] != "The printer on floor 2" || pa.prompts["brief"] != "A vague brief" {
		t.Fatalf("prompts by part message: %q", pa.prompts)
	}
	if got := dbq(t, "SELECT string_agg(item_code||':'||passed, ',' ORDER BY item_code) FROM exam_item_results WHERE attempt_id = '"+id+"'"); got != "brief:true,fixes:true,reply:true" {
		t.Fatalf("items: %s", got)
	}
	if got := dbq(t, "SELECT rubric_result->'criteria'->0->>'text'||'|'||(rubric_result->'criteria'->0->>'required') FROM exam_item_results WHERE attempt_id = '"+id+"' AND item_code = 'reply'"); got != "Names the cause|true" {
		t.Fatalf("rubric_result: %s", got)
	}
	if got := dbq(t, "SELECT count(*)||'|'||min(item_id)||'|'||(learner_id IS NOT NULL)||'|'||outcome FROM ai_reviews GROUP BY learner_id, outcome"); got != "2|exam:et-role/day-01:brief|true|ok" {
		t.Fatalf("ai_reviews: %s", got)
	}
	_, store := scoreWorker(t, nil)
	if n, err := store.ReviewCallsToday(context.Background(), evUUID(t, l)); err != nil || n != 0 {
		t.Fatalf("daily count with an exam call: %d %v", n, err)
	}
}

// The fixture variant on a real exam machine and a real checker: its solution holds, a wrong fix does not.
func TestExamCheckerOnRealDisks(t *testing.T) {
	bundle, err := catalog.BuildExamBundle(os.DirFS("../catalog/testdata/catalog"), "support-l1/day-01")
	if err != nil {
		t.Fatal(err)
	}
	dir := "../catalog/testdata/catalog/exams/support-l1/day-01/"
	read := func(name string) []byte {
		b, err := os.ReadFile(dir + name)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	rn := curlRunner{t: t}
	for _, tc := range []struct {
		fix        string
		wantPassed bool
		wantLines  []string
	}{
		{"solution.sh", true, []string{`"id":"queue-ready"`, `"passed":true,"reason":"ok"`}},
		{"wrong-driver.sh", false, []string{`"id":"queue-ready"`, `"passed":false,"reason":"wrong_content"`}},
	} {
		t.Run(tc.fix, func(t *testing.T) {
			id := uuid.NewString()
			t.Cleanup(func() {
				_ = rn.Destroy(context.Background(), id)
				_ = rn.DeleteDisk(context.Background(), id)
			})
			if _, err := rn.Create(context.Background(), id, "exam"); err != nil {
				t.Fatalf("create: %v", err)
			}
			for _, script := range []string{"setup.sh", tc.fix} {
				if res, err := rn.Setup(context.Background(), id, read(script)); err != nil || res.ExitCode != 0 {
					t.Fatalf("%s: %+v %v", script, res, err)
				}
			}
			if _, err := rn.Detach(context.Background(), id); err != nil {
				t.Fatalf("detach: %v", err)
			}
			sc := &server.CheckerScorer{Runner: rn, Bundles: memBundles{data: bundle.Data}}
			a := checkerAttempt(bundle, id)
			rs, err := sc.Score(context.Background(), a)
			if err != nil || len(rs) != 1 {
				t.Fatalf("score: %v %+v", err, rs)
			}
			if rs[0].Passed != tc.wantPassed {
				t.Fatalf("machine item passed %v, want %v:\n%s", rs[0].Passed, tc.wantPassed, rs[0].InternalOutput)
			}
			for _, w := range tc.wantLines {
				if !strings.Contains(rs[0].InternalOutput, w) {
					t.Errorf("internal output lacks %s:\n%s", w, rs[0].InternalOutput)
				}
			}
		})
	}
}

// checkerAttempt is the scorer's input for the fixture bundle with a single machine item and the disk id.
func checkerAttempt(b *catalog.Bundle, disk string) score.Attempt {
	return score.Attempt{ID: "real", VariantID: "support-l1/day-01", DiskID: disk,
		Bundle: score.Bundle{Key: b.Key(), SHA256: b.SHA256, Bytes: int64(len(b.Data))},
		Items:  []score.Item{{Code: "fixes", Kind: "machine"}}}
}
