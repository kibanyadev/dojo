package score

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/kibanyadev/dojo/internal/ai"
)

func fixture() Attempt {
	return Attempt{
		ID: "a1", PassItems: 2,
		Items: []Item{
			{Code: "fixes", Kind: "machine", Title: "Fixes"},
			{Code: "reply", Kind: "rubric", Title: "Reply"},
			{Code: "brief", Kind: "rubric", Title: "Brief"},
		},
		Rubrics: map[string][]Criterion{
			"reply": {{ID: "cause", Text: "Names the cause", Required: true}, {ID: "tone", Text: "Polite", Required: false}},
			"brief": {{ID: "scope", Text: "States the scope", Required: true}},
		},
		Answers: map[string]string{"reply": "The CAUSE was the queue.\nThanks.", "brief": ""},
	}
}

func byCode(t *testing.T, rs []ItemResult) map[string]ItemResult {
	t.Helper()
	m := map[string]ItemResult{}
	for _, r := range rs {
		m[r.Code] = r
	}
	return m
}

func TestStandinScoresEachItem(t *testing.T) {
	rs, err := Standin{}.Score(context.Background(), fixture())
	if err != nil {
		t.Fatal(err)
	}
	if len(rs) != 3 || rs[0].Code != "fixes" || rs[1].Code != "reply" || rs[2].Code != "brief" {
		t.Fatalf("order: %+v", rs)
	}
	m := byCode(t, rs)
	if !m["fixes"].Passed || !m["reply"].Passed || m["brief"].Passed {
		t.Fatalf("passed: %+v", rs)
	}
	if Passed(rs) != 2 {
		t.Fatalf("count %d", Passed(rs))
	}
	if m["reply"].LearnerSummary != "Met the bar." || m["brief"].LearnerSummary != "Did not meet the bar yet." {
		t.Fatalf("summaries: %q %q", m["reply"].LearnerSummary, m["brief"].LearnerSummary)
	}
	var doc struct {
		Criteria []struct {
			ID       string `json:"id"`
			Text     string `json:"text"`
			Required bool   `json:"required"`
			Met      bool   `json:"met"`
			Evidence string `json:"evidence"`
		} `json:"criteria"`
	}
	if err := json.Unmarshal(m["reply"].RubricResult, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Criteria) != 2 || doc.Criteria[0].ID != "cause" || !doc.Criteria[0].Met || doc.Criteria[0].Evidence != "The CAUSE was the queue." ||
		doc.Criteria[1].Met || doc.Criteria[1].Evidence != "" ||
		doc.Criteria[0].Text != "Names the cause" || !doc.Criteria[0].Required || doc.Criteria[1].Text != "Polite" || doc.Criteria[1].Required {
		t.Fatalf("criteria: %s", m["reply"].RubricResult)
	}
	if m["reply"].InternalOutput != "standin: cause" {
		t.Fatalf("internal: %q", m["reply"].InternalOutput)
	}
	if string(m["fixes"].RubricResult) != "{}" {
		t.Fatalf("machine rubric result: %s", m["fixes"].RubricResult)
	}
}

func TestStandinRequiredCriteriaDecide(t *testing.T) {
	a := fixture()
	a.Answers["reply"] = "tone only, polite words"
	rs, err := Standin{}.Score(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	if byCode(t, rs)["reply"].Passed {
		t.Fatal("an optional criterion alone must not pass")
	}
	a.Answers["reply"] = "cause"
	if rs, _ = (Standin{}).Score(context.Background(), a); !byCode(t, rs)["reply"].Passed {
		t.Fatal("every required criterion met must pass")
	}
	a.Answers["reply"] = "because"
	if rs, _ = (Standin{}).Score(context.Background(), a); byCode(t, rs)["reply"].Passed {
		t.Fatal("a criterion id must match as a whole word")
	}
}

func TestStandinMachineMarker(t *testing.T) {
	a := fixture()
	a.Answers["brief"] = "scope [[standin:fixes-fail]]"
	rs, err := Standin{}.Score(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	m := byCode(t, rs)
	if m["fixes"].Passed || m["fixes"].LearnerSummary != "Did not meet the bar yet." {
		t.Fatalf("fixes: %+v", m["fixes"])
	}
}

func TestStandinFailures(t *testing.T) {
	a := fixture()
	a.Answers["reply"] = "cause [[standin:error]]"
	if _, err := (Standin{}).Score(context.Background(), a); err == nil {
		t.Fatal("the error marker must fail the score")
	}
	a = fixture()
	delete(a.Rubrics, "brief")
	if _, err := (Standin{}).Score(context.Background(), a); err == nil {
		t.Fatal("a rubric item with no rubric must fail the score")
	}
	a = fixture()
	a.Items = append(a.Items, Item{Code: "x", Kind: "other"})
	if _, err := (Standin{}).Score(context.Background(), a); err == nil {
		t.Fatal("an unknown kind must fail the score")
	}
}

func TestStandinAnswerOverTheTokenCapFailsTheItem(t *testing.T) {
	a := fixture()
	a.Answers["reply"] = strings.Repeat("cause ", 8000)
	rs, err := (Standin{}).Score(context.Background(), a)
	if err != nil {
		t.Fatalf("a deterministic cap must not fail the score: %v", err)
	}
	if r := byCode(t, rs)["reply"]; r.Passed || r.LearnerSummary != "Did not meet the bar yet." {
		t.Fatalf("reply: %+v", r)
	}
}

func TestStandinHonorsCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := (Standin{}).Score(ctx, fixture()); err == nil {
		t.Fatal("a canceled context must fail")
	}
}

// A 12-criterion rubric met on long lines is a legal reply and must fit the exam output cap.
func TestStandinLargestRubricFitsTheOutputCap(t *testing.T) {
	a := fixture()
	var crit []Criterion
	var lines []string
	for i := 0; i < 12; i++ {
		id := fmt.Sprintf("criterion-%02d", i)
		crit = append(crit, Criterion{ID: id, Text: "Covers " + id, Required: true})
		lines = append(lines, id+" "+strings.Repeat("word ", 58))
	}
	a.Rubrics["reply"] = crit
	a.Answers["reply"] = strings.Join(lines, "\n")
	rs, err := (Standin{}).Score(context.Background(), a)
	if err != nil {
		t.Fatalf("a legal reply must not fail the score: %v", err)
	}
	if r := byCode(t, rs)["reply"]; !r.Passed {
		t.Fatalf("reply: %+v", r)
	}
}

func TestRubricItemRecordsTheCallAndCopiesTheCriteria(t *testing.T) {
	var got []string
	rec := func(u ai.Usage, outcome string) { got = append(got, outcome+"|"+u.Model) }
	it := Item{Code: "reply", Kind: "rubric", Title: "Reply"}
	r, err := RubricItem(context.Background(), ai.Standin{}, it, fixture().Rubrics["reply"], "the cause", "x: ", rec)
	if err != nil || !r.Passed || r.InternalOutput != "x: cause" || len(got) != 1 || !strings.HasPrefix(got[0], "ok|") {
		t.Fatalf("%+v %v %v", r, err, got)
	}
	got = nil
	if r, err = RubricItem(context.Background(), ai.Standin{}, it, fixture().Rubrics["reply"], "  ", "x: ", rec); err != nil || r.Passed || len(got) != 0 {
		t.Fatalf("an empty answer makes no call: %+v %v %v", r, err, got)
	}
	if !strings.Contains(string(r.RubricResult), `"text":"Names the cause","required":true,"met":false`) {
		t.Fatalf("criteria of an unanswered item: %s", r.RubricResult)
	}
}
