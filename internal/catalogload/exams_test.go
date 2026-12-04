package catalogload

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/kibanyadev/dojo/internal/catalog"
)

func TestExamRowsFromTheFixture(t *testing.T) {
	cat, err := catalog.Load(os.DirFS("../catalog/testdata/catalog"))
	if err != nil {
		t.Fatal(err)
	}
	defs, variants, err := examRows(cat, func(id string) (*catalog.Bundle, error) {
		return &catalog.Bundle{ID: id, Data: []byte("x"), SHA256: "ab"}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(defs) != 1 || defs[0].Role != "support-l1" || defs[0].DurationS != 10800 || defs[0].PauseS != 900 || !defs[0].TestOut {
		t.Fatalf("defs: %+v", defs)
	}
	var parts []map[string]string
	if err := json.Unmarshal([]byte(defs[0].Parts), &parts); err != nil || len(parts) != 4 || parts[0]["code"] != "ticket" || parts[0]["title"] != "A ticket from Javi" {
		t.Fatalf("parts: %s %v", defs[0].Parts, err)
	}
	if len(defs[0].Items) != 5 || defs[0].Items[0].Code != "fixes" {
		t.Fatalf("items: %+v", defs[0].Items)
	}
	if len(variants) != 1 || variants[0].ID != "support-l1/day-01" || variants[0].Role != "support-l1" || variants[0].Bundle.SHA256 != "ab" {
		t.Fatalf("variants: %+v", variants)
	}
	var defend []string
	if err := json.Unmarshal([]byte(variants[0].Defend), &defend); err != nil || len(defend) != 3 {
		t.Fatalf("defend: %s %v", variants[0].Defend, err)
	}
	var rubrics map[string][]map[string]any
	if err := json.Unmarshal([]byte(variants[0].Rubrics), &rubrics); err != nil || rubrics["reply"][0]["id"] != "cause" || rubrics["reply"][0]["required"] != true {
		t.Fatalf("rubrics: %s %v", variants[0].Rubrics, err)
	}
	var vparts map[string]map[string]any
	if err := json.Unmarshal([]byte(variants[0].Parts), &vparts); err != nil || vparts["ticket"]["body"] == "" || vparts["ticket"]["from"].(map[string]any)["name"] != "Javi" {
		t.Fatalf("variant parts: %s %v", variants[0].Parts, err)
	}
}

func TestMachineOnlyExamWritesEmptyRubrics(t *testing.T) {
	cat := &catalog.Catalog{Exams: []*catalog.Exam{{
		Role: "r", DurationMinutes: 30, PassItems: 1,
		Parts:    []catalog.ExamPart{{Code: "a", Title: "A"}},
		Items:    []catalog.ExamItem{{Code: "fixes", Kind: catalog.ExamKindMachine, Part: "a", Title: "T"}},
		Variants: []*catalog.Variant{{ID: "r/d", Parts: map[string]catalog.VariantPart{}, Defend: []string{"a", "b", "c"}}},
	}}}
	_, variants, err := examRows(cat, func(id string) (*catalog.Bundle, error) { return &catalog.Bundle{ID: id}, nil })
	if err != nil {
		t.Fatal(err)
	}
	if variants[0].Rubrics != "{}" {
		t.Fatalf("rubrics: %s", variants[0].Rubrics)
	}
}
