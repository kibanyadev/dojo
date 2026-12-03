package repo

import (
	"testing"
	"time"
)

func TestBuildQuota(t *testing.T) {
	from := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	next := time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC)
	const free = 36000
	cases := []struct {
		name            string
		plan            string
		used            int64
		softH, hardH    int64
		wantLeft        int64
		wantState       string
		wantAllow       int64
		wantCapsPresent bool
	}{
		{"unused", "free", 0, 0, 0, 36000, "ok", free, false},
		{"just under 80", "free", 28799, 0, 0, 7201, "ok", free, false},
		{"80 percent", "free", 28800, 0, 0, 7200, "low", free, false},
		{"59 s left", "free", 35941, 0, 0, 59, "out", free, false},
		{"60 s left", "free", 35940, 0, 0, 60, "low", free, false},
		{"over the allowance", "free", 40000, 0, 0, 0, "out", free, false},
		{"supporter under soft cap", "supporter", 100, 60 * 3600, 100 * 3600, 100*3600 - 100, "ok", 100 * 3600, true},
		{"supporter past soft cap", "supporter", 60 * 3600, 60 * 3600, 100 * 3600, 40 * 3600, "low", 100 * 3600, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			q := buildQuota(c.plan, from, next, c.used, free, c.softH, c.hardH)
			if q.LeftS != c.wantLeft || q.State != c.wantState || q.Allowance != c.wantAllow || (q.SoftCapS != nil) != c.wantCapsPresent || (q.HardCapS != nil) != c.wantCapsPresent {
				t.Fatalf("%+v", q)
			}
			if q.Month != "2027-01" || !q.ResetsAt.Equal(next) || q.PackLeftS != 0 {
				t.Fatalf("%+v", q)
			}
		})
	}
}

func TestHoursFlagParse(t *testing.T) {
	for raw, ok := range map[string]bool{"10": true, "0": true, "9999": true, "10000": false, "-1": false, "10.0": false, `"10"`: false, "1e1": false, "true": false, "null": false} {
		if hoursFlag.MatchString(raw) != ok {
			t.Errorf("%s: %v", raw, !ok)
		}
	}
}
