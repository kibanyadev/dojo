package catalog_test

import (
	"os"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/kibanyadev/dojo/internal/catalog"
)

const validExam = `role: support-l1
duration_minutes: 180
pause_minutes: 15
pass_items: 2
test_out: true
parts:
  - {code: ticket, title: A ticket}
  - {code: handoff, title: The handoff}
items:
  - {code: fixes, kind: machine, part: ticket, title: The fixes}
  - {code: handoff, kind: rubric, part: handoff, title: Your handoff}
`

const validVariant = `id: support-l1/day-01
parts:
  ticket:
    from: {name: Javi, role: Reception}
    body: The printer is stuck.
  handoff:
    from: {name: Carmen, role: Team lead}
    body: Leave a handoff.
rubrics:
  handoff:
    - {id: state, text: What is fixed, required: true}
    - {id: watch, text: What to watch, required: false}
defend:
  - One?
  - Two?
  - Three?
`

const validChecks = `checks:
  - id: conf-gone
    item: fixes
    label: The stuck job file is gone
    path: /var/spool/stuck
    absent: true
`

func TestParseExam(t *testing.T) {
	e, err := catalog.ParseExam("exams/support-l1/exam.yaml", []byte(validExam))
	if err != nil {
		t.Fatal(err)
	}
	if e.Role != "support-l1" || e.DurationS() != 10800 || e.PauseS() != 900 || e.PassItems != 2 || !e.TestOut {
		t.Errorf("exam = %+v (duration_s %d, pause_s %d)", e, e.DurationS(), e.PauseS())
	}
	if len(e.Parts) != 2 || len(e.Items) != 2 || e.Items[1].Kind != catalog.ExamKindRubric {
		t.Errorf("parts/items = %+v %+v", e.Parts, e.Items)
	}
}

func TestParseExamBoundaries(t *testing.T) {
	for _, tt := range []struct{ name, from, to string }{
		{"min duration", "duration_minutes: 180", "duration_minutes: 30"},
		{"max duration", "duration_minutes: 180", "duration_minutes: 240"},
		{"no pause", "pause_minutes: 15", "pause_minutes: 0"},
		{"max pause", "pause_minutes: 15", "pause_minutes: 30"},
		{"pass all items", "pass_items: 2", "pass_items: 1"},
		{"test_out omitted", "test_out: true\n", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := catalog.ParseExam("exam.yaml", []byte(replace(validExam, tt.from, tt.to))); err != nil {
				t.Error(err)
			}
		})
	}
}

func TestParseExamErrors(t *testing.T) {
	manyParts := "parts:\n"
	for _, c := range []string{"a", "b", "c", "d", "e", "f", "g"} {
		manyParts += "  - {code: " + c + ", title: T}\n"
	}
	tests := []struct {
		name, yaml, field string
	}{
		{"unknown key", validExam + "extra: 1\n", "extra"},
		{"empty", "", "empty"},
		{"duration low", replace(validExam, "duration_minutes: 180", "duration_minutes: 29"), "duration_minutes"},
		{"duration high", replace(validExam, "duration_minutes: 180", "duration_minutes: 241"), "duration_minutes"},
		{"pause high", replace(validExam, "pause_minutes: 15", "pause_minutes: 31"), "pause_minutes"},
		{"pause negative", replace(validExam, "pause_minutes: 15", "pause_minutes: -1"), "pause_minutes"},
		{"pass_items zero", replace(validExam, "pass_items: 2", "pass_items: 0"), "pass_items"},
		{"pass_items above items", replace(validExam, "pass_items: 2", "pass_items: 3"), "pass_items"},
		{"bad role", replace(validExam, "role: support-l1", "role: Support"), "role"},
		{"no parts", replace(validExam, "parts:\n  - {code: ticket, title: A ticket}\n  - {code: handoff, title: The handoff}\n", "parts: []\n"), "parts"},
		{"seven parts", replace(validExam, "parts:\n  - {code: ticket, title: A ticket}\n  - {code: handoff, title: The handoff}\n", manyParts), "parts"},
		{"part code twice", replace(validExam, "code: handoff, title: The handoff", "code: ticket, title: The handoff"), "parts[1].code"},
		{"part code bad", replace(validExam, "{code: ticket, title: A ticket}", "{code: Ticket, title: A ticket}"), "parts[0].code"},
		{"part code long", replace(validExam, "{code: ticket, title: A ticket}", "{code: aaaaaaaaaaaaaaaaaaaaaaaaa, title: A ticket}"), "parts[0].code"},
		{"part title empty", replace(validExam, "title: A ticket", `title: ""`), "parts[0].title"},
		{"part title long", replace(validExam, "title: A ticket", "title: "+strings.Repeat("a", 81)), "parts[0].title"},
		{"item kind", replace(validExam, "kind: machine", "kind: other"), "items[0].kind"},
		{"item part unknown", replace(validExam, "kind: machine, part: ticket", "kind: machine, part: nope"), "items[0].part"},
		{"item code twice", replace(validExam, "{code: handoff, kind: rubric", "{code: fixes, kind: rubric"), "items[1].code"},
		{"item title empty", replace(validExam, "title: The fixes", `title: ""`), "items[0].title"},
		{"part without item", replace(validExam, "part: handoff, title: Your handoff", "part: ticket, title: Your handoff"), "parts[1]"},
		{"no items", replace(validExam, "items:\n  - {code: fixes, kind: machine, part: ticket, title: The fixes}\n  - {code: handoff, kind: rubric, part: handoff, title: Your handoff}\n", "items: []\n"), "items"},
		{"float duration", replace(validExam, "duration_minutes: 180", "duration_minutes: 180.0"), "duration_minutes"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := catalog.ParseExam("exams/support-l1/exam.yaml", []byte(tt.yaml))
			if err == nil {
				t.Fatal("want an error")
			}
			msg := err.Error()
			if !strings.Contains(msg, "exams/support-l1/exam.yaml") || !strings.Contains(msg, tt.field) {
				t.Errorf("error %q lacks the file or %q", msg, tt.field)
			}
		})
	}
}

func TestParseExamItemsCap(t *testing.T) {
	y := "role: support-l1\nduration_minutes: 60\npause_minutes: 0\npass_items: 1\nparts:\n  - {code: p, title: P}\nitems:\n"
	for i := 0; i < 9; i++ {
		y += "  - {code: i" + string(rune('a'+i)) + ", kind: rubric, part: p, title: T}\n"
	}
	if _, err := catalog.ParseExam("e.yaml", []byte(y)); err == nil || !strings.Contains(err.Error(), "items") {
		t.Errorf("nine items: %v", err)
	}
}

func parsedExam(t *testing.T) *catalog.Exam {
	t.Helper()
	e, err := catalog.ParseExam("exam.yaml", []byte(validExam))
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestParseVariant(t *testing.T) {
	v, err := catalog.ParseVariant("v.yaml", []byte(validVariant), parsedExam(t))
	if err != nil {
		t.Fatal(err)
	}
	if v.ID != "support-l1/day-01" || v.Parts["ticket"].From.Name != "Javi" || len(v.Rubrics["handoff"]) != 2 || len(v.Defend) != 3 {
		t.Errorf("variant = %+v", v)
	}
	if !v.Rubrics["handoff"][0].Required || v.Rubrics["handoff"][1].Required {
		t.Errorf("required flags = %+v", v.Rubrics["handoff"])
	}
}

func TestParseVariantErrors(t *testing.T) {
	tests := []struct {
		name, yaml, field string
	}{
		{"unknown key", validVariant + "extra: 1\n", "extra"},
		{"id bad", replace(validVariant, "id: support-l1/day-01", "id: day-01"), "id"},
		{"id reserved", replace(validVariant, "id: support-l1/day-01", "id: support-l1/submit"), "id"},
		{"id other role", replace(validVariant, "id: support-l1/day-01", "id: other/day-01"), "id"},
		{"missing part", replace(validVariant, "  handoff:\n    from: {name: Carmen, role: Team lead}\n    body: Leave a handoff.\n", ""), "parts"},
		{"extra part", replace(validVariant, "rubrics:", "  extra:\n    from: {name: A, role: B}\n    body: x\nrubrics:"), "parts"},
		{"from name empty", replace(validVariant, "name: Javi", `name: ""`), "parts.ticket.from.name"},
		{"from role long", replace(validVariant, "role: Reception", "role: "+strings.Repeat("a", 41)), "parts.ticket.from.role"},
		{"body empty", replace(validVariant, "body: The printer is stuck.", `body: ""`), "parts.ticket.body"},
		{"body long", replace(validVariant, "body: The printer is stuck.", "body: "+strings.Repeat("a", 8193)), "parts.ticket.body"},
		{"rubric missing", replace(validVariant, "rubrics:\n  handoff:\n    - {id: state, text: What is fixed, required: true}\n    - {id: watch, text: What to watch, required: false}\n", "rubrics: {}\n"), "rubrics"},
		{"rubric for machine item", replace(validVariant, "rubrics:\n", "rubrics:\n  fixes:\n    - {id: a, text: b, required: true}\n"), "rubrics"},
		{"rubric empty list", replace(validVariant, "    - {id: state, text: What is fixed, required: true}\n    - {id: watch, text: What to watch, required: false}\n", "    []\n"), "rubrics.handoff"},
		{"none required", replace(validVariant, "required: true", "required: false"), "rubrics.handoff"},
		{"criterion id twice", replace(validVariant, "id: watch", "id: state"), "rubrics.handoff[1].id"},
		{"criterion id bad", replace(validVariant, "id: watch", "id: Watch"), "rubrics.handoff[1].id"},
		{"criterion id long", replace(validVariant, "id: watch", "id: "+strings.Repeat("a", 33)), "rubrics.handoff[1].id"},
		{"criterion text long", replace(validVariant, "text: What to watch", "text: "+strings.Repeat("a", 201)), "rubrics.handoff[1].text"},
		{"criterion text empty", replace(validVariant, "text: What to watch", `text: ""`), "rubrics.handoff[1].text"},
		{"defend two", replace(validVariant, "  - Three?\n", ""), "defend"},
		{"defend four", validVariant + "  - Four?\n", "defend"},
		{"defend empty", replace(validVariant, "  - Two?", `  - ""`), "defend[1]"},
		{"defend long", replace(validVariant, "  - Two?", "  - "+strings.Repeat("a", 301)), "defend[1]"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := catalog.ParseVariant("exams/support-l1/day-01/variant.yaml", []byte(tt.yaml), parsedExam(t))
			if err == nil {
				t.Fatal("want an error")
			}
			if msg := err.Error(); !strings.Contains(msg, "variant.yaml") || !strings.Contains(msg, tt.field) {
				t.Errorf("error %q lacks the file or %q", msg, tt.field)
			}
		})
	}
}

func TestParseVariantBoundaries(t *testing.T) {
	long := strings.Repeat("a", 300)
	y := replace(validVariant, "  - One?", "  - "+long, "text: What to watch", "text: "+strings.Repeat("b", 200),
		"body: The printer is stuck.", "body: "+strings.Repeat("c", 8192))
	if _, err := catalog.ParseVariant("v.yaml", []byte(y), parsedExam(t)); err != nil {
		t.Error(err)
	}
}

func examTree() fstest.MapFS {
	m := fixtureTree()
	m["exams/support-l1/exam.yaml"] = &fstest.MapFile{Data: []byte(validExam)}
	m["exams/support-l1/day-01/variant.yaml"] = &fstest.MapFile{Data: []byte(validVariant)}
	m["exams/support-l1/day-01/setup.sh"] = &fstest.MapFile{Data: []byte("#!/bin/sh\n")}
	m["exams/support-l1/day-01/checks/checks.yaml"] = &fstest.MapFile{Data: []byte(validChecks)}
	return m
}

func TestLoadReadsExams(t *testing.T) {
	c, err := catalog.Load(examTree())
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Exams) != 1 || c.Exams[0].Role != "support-l1" || len(c.Exams[0].Variants) != 1 || c.Exams[0].Variants[0].ID != "support-l1/day-01" {
		t.Fatalf("exams = %+v", c.Exams)
	}
	if string(c.Exams[0].Variants[0].Setup) != "#!/bin/sh\n" {
		t.Errorf("setup = %q", c.Exams[0].Variants[0].Setup)
	}
}

func TestLoadAllowsARoleWithAnExamAndNoVariant(t *testing.T) {
	m := examTree()
	delete(m, "exams/support-l1/day-01/variant.yaml")
	delete(m, "exams/support-l1/day-01/setup.sh")
	delete(m, "exams/support-l1/day-01/checks/checks.yaml")
	c, err := catalog.Load(m)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Exams) != 1 || len(c.Exams[0].Variants) != 0 {
		t.Errorf("exams = %+v", c.Exams)
	}
}

func TestLoadAllowsARoleWithAnExamFlagAndNoExamFile(t *testing.T) {
	c, err := catalog.Load(fixtureTree())
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Exams) != 0 {
		t.Errorf("exams = %+v", c.Exams)
	}
}

func TestLoadExamCrossChecks(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(fstest.MapFS)
		want   string
	}{
		{"exam role differs from directory", func(m fstest.MapFS) {
			m["exams/support-l1/exam.yaml"] = &fstest.MapFile{Data: []byte(replace(validExam, "role: support-l1", "role: foundations"))}
		}, "exams/support-l1/exam.yaml: role"},
		{"role without has_exam", func(m fstest.MapFS) {
			m["exams/foundations/exam.yaml"] = &fstest.MapFile{Data: []byte(replace(validExam, "role: support-l1", "role: foundations"))}
		}, "exams/foundations/exam.yaml: role"},
		{"role not in catalog", func(m fstest.MapFS) {
			m["exams/ghost/exam.yaml"] = &fstest.MapFile{Data: []byte(replace(validExam, "role: support-l1", "role: ghost"))}
		}, "exams/ghost/exam.yaml: role"},
		{"variant without exam.yaml", func(m fstest.MapFS) {
			delete(m, "exams/support-l1/exam.yaml")
		}, "exams/support-l1"},
		{"variant id differs from directory", func(m fstest.MapFS) {
			m["exams/support-l1/day-01/variant.yaml"] = &fstest.MapFile{Data: []byte(replace(validVariant, "day-01", "day-09"))}
		}, "exams/support-l1/day-01/variant.yaml: id"},
		{"variant without setup.sh", func(m fstest.MapFS) { delete(m, "exams/support-l1/day-01/setup.sh") }, "setup.sh"},
		{"variant broken", func(m fstest.MapFS) {
			m["exams/support-l1/day-01/variant.yaml"] = &fstest.MapFile{Data: []byte("nope: 1\n")}
		}, "exams/support-l1/day-01/variant.yaml"},
		{"setup.sh without variant.yaml", func(m fstest.MapFS) {
			m["exams/support-l1/day-02/setup.sh"] = &fstest.MapFile{Data: []byte("x")}
		}, "exams/support-l1/day-02"},
		{"exam file broken", func(m fstest.MapFS) {
			m["exams/support-l1/exam.yaml"] = &fstest.MapFile{Data: []byte("nope: 1\n")}
		}, "exams/support-l1/exam.yaml"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := examTree()
			tt.mutate(m)
			if _, err := catalog.Load(m); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error %v lacks %q", err, tt.want)
			}
		})
	}
}

func TestExamsIsAReservedRoleSlug(t *testing.T) {
	_, err := catalog.ParseCatalog("catalog.yaml", []byte(replace(validCatalog, "slug: foundations", "slug: exams")))
	if err == nil || !strings.Contains(err.Error(), "reserved") {
		t.Errorf("error = %v", err)
	}
}

func TestFixtureExam(t *testing.T) {
	c, err := catalog.Load(os.DirFS("testdata/catalog"))
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Exams) != 1 {
		t.Fatalf("exams = %d", len(c.Exams))
	}
	e := c.Exams[0]
	if e.Role != "support-l1" || e.DurationS() != 10800 || e.PauseS() != 900 || e.PassItems != 4 || !e.TestOut || len(e.Items) != 5 || len(e.Parts) != 4 {
		t.Errorf("exam = %+v", e)
	}
	if len(e.Variants) != 1 || e.Variants[0].ID != "support-l1/day-01" || len(e.Variants[0].Defend) != 3 {
		t.Fatalf("variants = %+v", e.Variants)
	}
	// The stand-in passes a rubric item on its required ids as whole words (R45): each item needs one.
	for _, it := range e.Items {
		if it.Kind != catalog.ExamKindRubric {
			continue
		}
		var required int
		for _, c := range e.Variants[0].Rubrics[it.Code] {
			if c.Required {
				required++
			}
		}
		if required == 0 {
			t.Errorf("item %s has no required criterion", it.Code)
		}
	}
}
