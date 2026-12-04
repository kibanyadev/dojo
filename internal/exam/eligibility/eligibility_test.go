package eligibility

import (
	"encoding/json"
	"testing"
	"time"
)

var now = time.Date(2027, 2, 14, 10, 0, 0, 0, time.UTC)

func ready() Facts { return Facts{Ready: true, Now: now} }

func codes(rs []Reason) []string {
	out := []string{}
	for _, r := range rs {
		out = append(out, r.Code)
	}
	return out
}

func TestCheckReasonsInOrder(t *testing.T) {
	later, past := now.Add(48*time.Hour), now.Add(-time.Hour)
	cases := []struct {
		name string
		mod  func(*Facts)
		want []string
	}{
		{"eligible", func(*Facts) {}, []string{}},
		{"not ready", func(f *Facts) { f.Ready = false }, []string{"exam_not_ready"}},
		{"passed", func(f *Facts) { f.Passed = true }, []string{"passed"}},
		{"tickets left", func(f *Facts) { f.TicketsLeft = 3 }, []string{"tickets_left"}},
		{"test out skips the tickets", func(f *Facts) { f.TicketsLeft = 3; f.TestOut, f.TestOutAllowed = true, true }, []string{}},
		{"test out asked but not allowed", func(f *Facts) { f.TicketsLeft = 3; f.TestOut = true }, []string{"tickets_left"}},
		{"another role open", func(f *Facts) { f.Open = &Open{Role: "systems-l2"} }, []string{"open_attempt"}},
		{"own preflight never counts", func(f *Facts) { f.Open = &Open{Role: "support-l1", OwnPreflight: true} }, []string{}},
		{"same role but running counts", func(f *Facts) { f.Open = &Open{Role: "support-l1"} }, []string{"open_attempt"}},
		{"retry date ahead", func(f *Facts) { f.RetryAfter = &later }, []string{"retry_wait"}},
		{"retry date past", func(f *Facts) { f.RetryAfter = &past }, []string{}},
		{"advanced without supporter", func(f *Facts) { f.Advanced = true }, []string{"supporter_only"}},
		{"advanced as supporter", func(f *Facts) { f.Advanced, f.Supporter = true, true }, []string{}},
		{"every rule in order", func(f *Facts) {
			f.Ready, f.Passed, f.TicketsLeft, f.Open, f.RetryAfter, f.Advanced = false, true, 2, &Open{Role: "x"}, &later, true
		}, []string{"exam_not_ready", "passed", "tickets_left", "open_attempt", "retry_wait", "supporter_only"}},
	}
	for _, c := range cases {
		f := ready()
		c.mod(&f)
		got := codes(Check(f))
		if len(got) != len(c.want) {
			t.Fatalf("%s: %v, want %v", c.name, got, c.want)
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Errorf("%s: %v, want %v", c.name, got, c.want)
			}
		}
	}
}

func TestCheckReasonJSON(t *testing.T) {
	later := now.Add(48 * time.Hour)
	f := ready()
	f.TicketsLeft, f.RetryAfter, f.Open = 3, &later, &Open{Role: "systems-l2"}
	b, _ := json.Marshal(Check(f))
	want := `[{"code":"tickets_left","count":3},{"code":"open_attempt","role":"systems-l2"},{"code":"retry_wait","retry_after":"2027-02-16T10:00:00Z"}]`
	if string(b) != want {
		t.Fatalf("%s\nwant %s", b, want)
	}
	if b, _ := json.Marshal(Check(ready())); string(b) != "[]" {
		t.Fatalf("no reasons must be an empty array: %s", b)
	}
}

func TestLatest(t *testing.T) {
	a, b := now, now.Add(time.Hour)
	if Latest(nil, nil) != nil {
		t.Fatal("two nils")
	}
	if got := Latest(&a, nil); got != &a {
		t.Fatal("a only")
	}
	if got := Latest(nil, &b); got != &b {
		t.Fatal("b only")
	}
	if got := Latest(&a, &b); got != &b {
		t.Fatal("later wins")
	}
}
