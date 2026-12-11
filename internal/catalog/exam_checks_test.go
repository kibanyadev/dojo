package catalog_test

import (
	"strings"
	"testing"
	"testing/fstest"

	"github.com/kibanyadev/dojo/internal/catalog"
)

const checksWithWatch = `watch: [/etc/exam-fixture/printer.conf]
checks:
  - id: ready
    item: fixes
    label: The queue is ready
    path: /etc/exam-fixture/printer.conf
    text: {has_line: "queue=ready"}
`

const baselineFor = `{"/etc/exam-fixture/printer.conf": {"type": "file", "mode": "0644", "uid": 0, "gid": 0, "size": 1}}`

func TestLoadReadsChecks(t *testing.T) {
	m := examTree()
	m["exams/support-l1/day-01/checks/checks.yaml"] = &fstest.MapFile{Data: []byte(checksWithWatch)}
	m["exams/support-l1/day-01/checks/baseline.json"] = &fstest.MapFile{Data: []byte(baselineFor)}
	m["exams/support-l1/day-01/solution.sh"] = &fstest.MapFile{Data: []byte("s")}
	m["exams/support-l1/day-01/wrong-queue.sh"] = &fstest.MapFile{Data: []byte("w")}
	c, err := catalog.Load(m)
	if err != nil {
		t.Fatal(err)
	}
	v := c.Exams[0].Variants[0]
	if len(v.Checks.Checks) != 1 || len(v.Baseline) != 1 {
		t.Errorf("checks = %+v, baseline = %+v", v.Checks, v.Baseline)
	}
}

func TestLoadRefusesBadChecks(t *testing.T) {
	const dir = "exams/support-l1/day-01/"
	tests := []struct {
		name   string
		mutate func(fstest.MapFS)
		want   string
	}{
		{"machine item without checks dir", func(m fstest.MapFS) {
			delete(m, dir+"checks/checks.yaml")
		}, "checks"},
		{"checks.yaml missing in checks/", func(m fstest.MapFS) {
			delete(m, dir+"checks/checks.yaml")
			m[dir+"checks/baseline.json"] = &fstest.MapFile{Data: []byte("{}")}
		}, "has no checks.yaml"},
		{"watch path missing from the baseline", func(m fstest.MapFS) {
			m[dir+"checks/checks.yaml"] = &fstest.MapFile{Data: []byte(checksWithWatch)}
			m[dir+"checks/baseline.json"] = &fstest.MapFile{Data: []byte("{}")}
		}, "no baseline"},
		{"watch with no baseline.json", func(m fstest.MapFS) {
			m[dir+"checks/checks.yaml"] = &fstest.MapFile{Data: []byte(checksWithWatch)}
		}, "baseline.json"},
		{"path outside the roots", func(m fstest.MapFS) {
			m[dir+"checks/checks.yaml"] = &fstest.MapFile{Data: []byte(strings.Replace(validChecks, "/var/spool/stuck", "/usr/bin/x", 1))}
		}, "under one of"},
		{"check names a rubric item", func(m fstest.MapFS) {
			m[dir+"checks/checks.yaml"] = &fstest.MapFile{Data: []byte(strings.Replace(validChecks, "item: fixes", "item: handoff", 1))}
		}, "not a machine item"},
		{"other file in the variant", func(m fstest.MapFS) {
			m[dir+"fix.sh"] = &fstest.MapFile{Data: []byte("x")}
		}, "fix.sh"},
		{"other file in checks", func(m fstest.MapFS) {
			m[dir+"checks/run.sh"] = &fstest.MapFile{Data: []byte("x")}
		}, "run.sh"},
		{"wrong without the prefix", func(m fstest.MapFS) {
			m[dir+"wrong.sh"] = &fstest.MapFile{Data: []byte("x")}
		}, "wrong.sh"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := examTree()
			tt.mutate(m)
			if _, err := catalog.Load(m); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("err = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestLoadAllowsAnExamWithoutMachineItemsAndNoChecks(t *testing.T) {
	m := examTree()
	delete(m, "exams/support-l1/day-01/checks/checks.yaml")
	m["exams/support-l1/exam.yaml"] = &fstest.MapFile{Data: []byte(strings.Replace(validExam, "kind: machine", "kind: rubric", 1))}
	v := strings.Replace(validVariant, "rubrics:\n", "rubrics:\n  fixes:\n    - {id: a, text: b, required: true}\n", 1)
	m["exams/support-l1/day-01/variant.yaml"] = &fstest.MapFile{Data: []byte(v)}
	if _, err := catalog.Load(m); err != nil {
		t.Fatal(err)
	}
}
