package admin

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestDuration(t *testing.T) {
	for _, c := range []struct {
		sec  int64
		want string
	}{
		{-5, "0 min"}, {0, "0 min"}, {30, "less than 1 min"}, {60, "1 min"}, {2100, "35 min"},
		{3600, "1 h"}, {7500, "2 h 5 min"}, {36000, "10 h"},
	} {
		if got := duration(c.sec); got != c.want {
			t.Errorf("duration(%d) = %q, want %q", c.sec, got, c.want)
		}
	}
}

func TestParseAllowance(t *testing.T) {
	s := func(v string) *string { return &v }
	for _, c := range []struct {
		raw  *string
		want int64
	}{
		{nil, 0}, {s("10"), 36000}, {s("0"), 0}, {s("10.5"), 0}, {s("-1"), 0}, {s("12345"), 0}, {s("x"), 0},
	} {
		if got := parseAllowance(c.raw); got != c.want {
			t.Errorf("parseAllowance(%v) = %d, want %d", c.raw, got, c.want)
		}
	}
}

func TestHostedHoursMonthMath(t *testing.T) {
	h := HostedHours{UsedSeconds: 8*3600 + 15*60, AllowanceSeconds: 36000, MonthStart: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	for got, want := range map[string]string{
		h.Used(): "8 h 15 min", h.Allowance(): "10 h", h.Left(): "1 h 45 min", h.Resets(): "1 Jan 2027", h.Month(): "December 2026",
	} {
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
	over := HostedHours{UsedSeconds: 40000, AllowanceSeconds: 36000, MonthStart: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	if over.Left() != "0 min" || over.Resets() != "1 Feb 2026" {
		t.Errorf("over allowance: left %q resets %q", over.Left(), over.Resets())
	}
}

func TestViewShowsHostedHoursAndMachine(t *testing.T) {
	e := newEnv(t)
	exp := time.Date(2026, 12, 3, 11, 0, 0, 0, time.UTC)
	e.learners.view = LearnerView{
		ID: someID, Username: "diego-daw", GithubLogin: "diegom-dev", Language: "es",
		Hosted:  HostedHours{UsedSeconds: 7500, AllowanceSeconds: 36000, Sessions: 3, MonthStart: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)},
		Machine: &MachineView{Kind: "lab", State: "running", Ticket: "support-l1/perms-03", StartedAt: exp.Add(-time.Hour), ExpiresAt: &exp},
	}
	body := e.do(http.MethodGet, "/learners/"+someID, signedIn(t, e)).Body.String()
	for _, want := range []string{"Hosted hours", "December 2026", "2 h 5 min used of 10 h, 7 h 55 min left", "1 Jan 2027",
		"Practice lab for support-l1/perms-03", "In use", "3 Dec 2026 11:00 UTC"} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	e.learners.view.Machine = nil
	if body := e.do(http.MethodGet, "/learners/"+someID, signedIn(t, e)).Body.String(); !strings.Contains(body, "No hosted machine right now.") {
		t.Errorf("no-machine page: %s", body)
	}
}
