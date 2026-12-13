package flags

import (
	"errors"
	"strings"
	"testing"
)

func TestRegistryKeys(t *testing.T) {
	want := map[string]struct {
		kind     Kind
		min, max int
	}{
		"hosted_labs_open":        {KindBool, 0, 0},
		"max_concurrent_machines": {KindInt, 0, 500},
		"max_free_lab_machines":   {KindInt, 0, 500},
		"warm_pool_size":          {KindInt, 0, 50},
		"free_hosted_h":           {KindInt, 0, 100},
		"ai_reviews_enabled":      {KindBool, 0, 0},
		"supporter_soft_cap_h":    {KindInt, 1, MaxHours},
		"supporter_hard_cap_h":    {KindInt, 1, MaxHours},
		"max_exam_machines":       {KindInt, 0, 100},
		"exam_warm_pool_size":     {KindInt, 0, 20},
		"pass_review_required":    {KindBool, 0, 0},
		"exam_spend_alarm_h":      {KindInt, 0, 100000},
	}
	if len(All()) != len(want) {
		t.Fatalf("registry has %d keys, want %d", len(All()), len(want))
	}
	for k, w := range want {
		d, ok := Lookup(k)
		if !ok {
			t.Fatalf("%s missing", k)
		}
		if d.Kind != w.kind || d.Min != w.min || d.Max != w.max || d.Effect == "" {
			t.Errorf("%s = %+v", k, d)
		}
	}
	if _, ok := Lookup("nope"); ok {
		t.Error("unknown key found")
	}
	for _, d := range All() {
		if strings.Contains(d.Effect, "—") {
			t.Errorf("%s effect has an em-dash", d.Key)
		}
	}
}

func TestParse(t *testing.T) {
	tests := []struct {
		key, in, want string
		err           error
	}{
		{"hosted_labs_open", "true", "true", nil},
		{"hosted_labs_open", "false", "false", nil},
		{"hosted_labs_open", "on", "", ErrInvalid},
		{"hosted_labs_open", "1", "", ErrInvalid},
		{"warm_pool_size", "0", "0", nil},
		{"warm_pool_size", "50", "50", nil},
		{"warm_pool_size", " 7 ", "7", nil},
		{"warm_pool_size", "51", "", ErrOutOfRange},
		{"max_exam_machines", "100", "100", nil},
		{"max_exam_machines", "101", "", ErrOutOfRange},
		{"exam_warm_pool_size", "20", "20", nil},
		{"exam_warm_pool_size", "21", "", ErrOutOfRange},
		{"warm_pool_size", "-1", "", ErrOutOfRange},
		{"warm_pool_size", "1.5", "", ErrInvalid},
		{"warm_pool_size", "", "", ErrInvalid},
		{"warm_pool_size", "+5", "", ErrInvalid},
		{"warm_pool_size", "abc", "", ErrInvalid},
		{"warm_pool_size", "99999999999999999999", "", ErrInvalid},
		{"max_concurrent_machines", "500", "500", nil},
		{"max_concurrent_machines", "501", "", ErrOutOfRange},
		{"free_hosted_h", "100", "100", nil},
		{"free_hosted_h", "101", "", ErrOutOfRange},
		{"supporter_soft_cap_h", "0", "", ErrOutOfRange},
		{"supporter_soft_cap_h", "1", "1", nil},
		{"supporter_hard_cap_h", "0", "", ErrOutOfRange},
		{"supporter_hard_cap_h", "745", "", ErrOutOfRange},
		{"ai_reviews_enabled", "true", "true", nil},
		{"nope", "1", "", ErrNotEditable},
	}
	for _, tc := range tests {
		t.Run(tc.key+"/"+tc.in, func(t *testing.T) {
			v, err := Parse(tc.key, tc.in)
			if !errors.Is(err, tc.err) {
				t.Fatalf("err = %v, want %v", err, tc.err)
			}
			if err == nil && string(v.JSON()) != tc.want {
				t.Fatalf("json = %s, want %s", v.JSON(), tc.want)
			}
		})
	}
}

func TestOutOfRangeMessage(t *testing.T) {
	_, err := Parse("max_concurrent_machines", "501")
	if got := err.Error(); got != "That value is out of range (0 to 500)." {
		t.Fatalf("got %q", got)
	}
}

func TestDecode(t *testing.T) {
	tests := []struct {
		key, raw string
		ok       bool
		int      int
		bool     bool
	}{
		{"hosted_labs_open", "true", true, 0, true},
		{"hosted_labs_open", "false", true, 0, false},
		{"hosted_labs_open", `"true"`, false, 0, false},
		{"hosted_labs_open", "1", false, 0, false},
		{"warm_pool_size", "3", true, 3, false},
		{"warm_pool_size", "3.0", false, 0, false},
		{"warm_pool_size", "+3", false, 0, false},
		{"warm_pool_size", "03", false, 0, false},
		{"warm_pool_size", "-0", false, 0, false},
		{"warm_pool_size", "0", true, 0, false},
		{"warm_pool_size", "3.5", false, 0, false},
		{"warm_pool_size", `"3"`, false, 0, false},
		{"warm_pool_size", "true", false, 0, false},
		{"warm_pool_size", "null", false, 0, false},
		{"warm_pool_size", "", false, 0, false},
		{"warm_pool_size", "999", false, 0, false},
	}
	for _, tc := range tests {
		t.Run(tc.key+"/"+tc.raw, func(t *testing.T) {
			v, ok := Decode(tc.key, []byte(tc.raw))
			if ok != tc.ok {
				t.Fatalf("ok = %v, want %v", ok, tc.ok)
			}
			if ok && (v.Int != tc.int || v.Bool != tc.bool) {
				t.Fatalf("value = %+v", v)
			}
		})
	}
	if _, ok := Decode("nope", []byte("1")); ok {
		t.Error("unknown key decoded")
	}
}

func TestSameValue(t *testing.T) {
	a, _ := Parse("warm_pool_size", "5")
	if !a.Same([]byte(" 5 ")) || a.Same([]byte("6")) || a.Same([]byte("5.0")) {
		t.Error("Same compares the canonical JSON only")
	}
}

func TestCheckCaps(t *testing.T) {
	tests := []struct {
		name       string
		key        string
		val        int
		soft, hard int
		wantErr    error
		msg        string
	}{
		{"soft below hard", "supporter_soft_cap_h", 60, 0, 100, nil, ""},
		{"soft equals hard", "supporter_soft_cap_h", 100, 0, 100, nil, ""},
		{"soft above hard", "supporter_soft_cap_h", 101, 0, 100, ErrCapOrder, "The soft cap cannot be above the hard cap (100)."},
		{"hard above soft", "supporter_hard_cap_h", 100, 60, 0, nil, ""},
		{"hard below soft", "supporter_hard_cap_h", 59, 60, 0, ErrCapOrder, "The hard cap cannot be below the soft cap (60)."},
		{"other key ignored", "warm_pool_size", 5, 60, 10, nil, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckCaps(tc.key, tc.val, tc.soft, tc.hard)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if err != nil && err.Error() != tc.msg {
				t.Fatalf("msg = %q, want %q", err.Error(), tc.msg)
			}
		})
	}
}

func TestEffectLines(t *testing.T) {
	want := map[string]string{
		"hosted_labs_open":        "Learners can start hosted labs. Reaches every API task within 30 seconds; running labs are not stopped when it closes.",
		"max_concurrent_machines": "Every running machine, warm ones included. Lowering it stops nothing: new starts wait in line.",
		"max_free_lab_machines":   "Lab machines learners hold. Lowering it stops nothing: new starts wait in line.",
		"warm_pool_size":          "Spare machines kept running so a start is fast. Each costs money while it waits.",
		"free_hosted_h":           "Free hosted hours a month. Applies to the next start; a running session keeps its stop time.",
		"supporter_soft_cap_h":    "Supporter hours after which we ask for an hour pack.",
		"supporter_hard_cap_h":    "Supporter hours after which hosted machines stop for the month.",
		"ai_reviews_enabled":      "Writing-task and feedback reviews. Reaches every API task within 30 seconds.",
	}
	for k, e := range want {
		if d, ok := Lookup(k); !ok || d.Effect != e {
			t.Errorf("%s effect = %q", k, d.Effect)
		}
	}
}

func TestCheckLimits(t *testing.T) {
	stored := func(m map[string]int) func(string) (int, bool) {
		return func(k string) (int, bool) { v, ok := m[k]; return v, ok }
	}
	all := map[string]int{"max_concurrent_machines": 10, "max_exam_machines": 4, "exam_warm_pool_size": 2}
	tests := []struct {
		name string
		key  string
		val  int
		have map[string]int
		msg  string
	}{
		{"slots at the ceiling", "max_exam_machines", 10, all, ""},
		{"slots above the ceiling", "max_exam_machines", 11, all, "The exam slots cannot be above the machine ceiling (10)."},
		{"slots at the pool", "max_exam_machines", 2, all, ""},
		{"slots below the pool", "max_exam_machines", 1, all, "The exam slots cannot be below the exam warm pool (2)."},
		{"pool at the slots", "exam_warm_pool_size", 4, all, ""},
		{"pool above the slots", "exam_warm_pool_size", 5, all, "The exam warm pool cannot be above the exam slots (4)."},
		{"ceiling at the slots", "max_concurrent_machines", 4, all, ""},
		{"ceiling below the slots", "max_concurrent_machines", 3, all, "The machine ceiling cannot be below the exam slots (4)."},
		{"missing partners impose nothing", "max_exam_machines", 99, map[string]int{}, ""},
		{"other key", "warm_pool_size", 50, all, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckLimits(tc.key, tc.val, stored(tc.have))
			if tc.msg == "" {
				if err != nil {
					t.Fatalf("err = %v", err)
				}
				return
			}
			if !errors.Is(err, ErrCapOrder) || err.Error() != tc.msg {
				t.Fatalf("err = %v, want %q", err, tc.msg)
			}
		})
	}
}

func TestLinkedKeys(t *testing.T) {
	for _, k := range []string{"max_exam_machines", "exam_warm_pool_size", "max_concurrent_machines", "supporter_soft_cap_h"} {
		found := false
		for _, l := range LinkedKeys(k) {
			found = found || l == k
		}
		if !found {
			t.Errorf("%s not in its own linked keys", k)
		}
	}
	if LinkedKeys("warm_pool_size") != nil {
		t.Error("an unlinked key has linked keys")
	}
}

func TestPassReviewRequiredReadsTrueUnlessFalse(t *testing.T) {
	cases := []struct {
		raw  string
		want bool
	}{
		{"true", true}, {"false", false}, {" false\n", false},
		{"", true}, {"null", true}, {"0", true}, {`"false"`, true}, {"False", true}, {"{", true}, {"1", true},
	}
	for _, c := range cases {
		if got := PassReviewRequired([]byte(c.raw)); got != c.want {
			t.Errorf("%q = %v, want %v", c.raw, got, c.want)
		}
	}
	if !PassReviewRequired(nil) {
		t.Error("a missing value must read true")
	}
}

func TestSpendOver(t *testing.T) {
	tests := []struct {
		name    string
		seconds int64
		alarmH  int
		want    bool
	}{
		{"below", 1000*3600 - 1, 1000, false},
		{"at", 1000 * 3600, 1000, true},
		{"over", 1000*3600 + 1, 1000, true},
		{"off at 0", 5000 * 3600, 0, false},
		{"none used", 0, 1, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := SpendOver(tt.seconds, tt.alarmH); got != tt.want {
				t.Errorf("SpendOver(%d, %d) = %v, want %v", tt.seconds, tt.alarmH, got, tt.want)
			}
		})
	}
}
