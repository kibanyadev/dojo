package cli

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/kibanyadev/dojo/internal/state"
)

func quotaJSON(state string, used, allow, left int, caps string) string {
	return fmt.Sprintf(`,"quota":{"plan":"free","month":"2027-01","used_s":%d,"allowance_s":%d,"left_s":%d,%s"pack_left_s":0,"state":%q,"resets_at":"2027-02-01T00:00:00Z"}`,
		used, allow, left, caps, state)
}

func TestStatusQuotaStates(t *testing.T) {
	const capsNull = `"soft_cap_s":null,"hard_cap_s":null,`
	for _, c := range []struct{ name, extra, want string }{
		{"ok", quotaJSON("ok", 12000, 36000, 24000, capsNull),
			"Hosted hours this month: 3 h 20 min used of 10 h, 6 h 40 min left. They reset on 1 February.\n"},
		{"low", quotaJSON("low", 30000, 36000, 6000, capsNull),
			"Hosted hours this month: 8 h 20 min used of 10 h, 1 h 40 min left. They are running low. They reset on 1 February.\n"},
		{"minutes only", quotaJSON("ok", 2700, 36000, 33300, capsNull),
			"Hosted hours this month: 45 min used of 10 h, 9 h 15 min left."},
		{"out", quotaJSON("out", 36000, 36000, 0, capsNull),
			"Hosted hours this month: all 10 h used. They reset on 1 February. Local labs on your own computer have no limit.\n"},
		{"caps", quotaJSON("low", 219600, 360000, 140400, `"soft_cap_s":216000,"hard_cap_s":360000,`),
			"Hosted hours this month: 61 h used. Fair use: past 60 h we ask you to buy an hour pack, and hosted machines stop at 100 h. They reset on 1 February.\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := hostedEnv(t, &fakeHosted{meExtra: c.extra})
			if err := e.run(t, "status", "--quota"); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(e.out.String(), c.want) || strings.Contains(e.out.String(), "Login:") {
				t.Errorf("got %q, want %q", e.out, c.want)
			}
		})
	}
}

func TestStatusQuotaResetDateIsUTC(t *testing.T) {
	t.Setenv("TZ", "America/Los_Angeles")
	e := hostedEnv(t, &fakeHosted{meExtra: quotaJSON("ok", 0, 36000, 36000, `"soft_cap_s":null,"hard_cap_s":null,`)})
	if err := e.run(t, "status", "--quota"); err != nil || !strings.Contains(e.out.String(), "reset on 1 February.") {
		t.Errorf("%v %q", err, e.out)
	}
}

func TestStatusQuotaUnavailable(t *testing.T) {
	for _, c := range []struct {
		name  string
		f     *fakeHosted
		login bool
		want  string
	}{
		{"logged out", &fakeHosted{}, false, quotaNeedsLogin},
		{"expired token", &fakeHosted{meCode: 401}, true, quotaNeedsLogin},
		{"server error", &fakeHosted{meCode: 500}, true, quotaUnknown},
		{"no quota object", &fakeHosted{}, true, quotaUnknown},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := hostedEnv(t, c.f)
			if !c.login {
				if err := state.RemoveToken(); err != nil {
					t.Fatal(err)
				}
			}
			if err := e.run(t, "status", "--quota"); err != nil || strings.TrimSpace(e.out.String()) != c.want {
				t.Errorf("%v %q, want %q", err, e.out, c.want)
			}
		})
	}
}

func TestStatusQuotaOffline(t *testing.T) {
	e := hostedEnv(t, &fakeHosted{})
	e.app.Login.APIURL = "http://127.0.0.1:1"
	if err := e.run(t, "status", "--quota"); err != nil || strings.TrimSpace(e.out.String()) != quotaUnknown {
		t.Errorf("%v %q", err, e.out)
	}
}

func TestStartOutOfHoursCopy(t *testing.T) {
	const capsNull = `"soft_cap_s":null,"hard_cap_s":null,`
	for _, c := range []struct{ name, body, me, want string }{
		{"hours_used", `{"error":"hours_used","resets_at":"2027-02-01T00:00:00Z"}`, quotaJSON("out", 36000, 36000, 0, capsNull),
			"You have used your 10 hosted hours for January. They reset on 1 February. Local labs on your own computer have no limit.\n"},
		{"hours_used without me", `{"error":"hours_used","resets_at":"2027-02-01T00:00:00Z"}`, "",
			"You have used your hosted hours for January. They reset on 1 February. Local labs on your own computer have no limit.\n"},
		{"fair_use", `{"error":"fair_use_reached","resets_at":"2027-02-01T00:00:00Z"}`, quotaJSON("out", 360000, 0, 0, `"soft_cap_s":216000,"hard_cap_s":360000,`),
			"You have reached the fair-use limit of 100 h of hosted time for January. They reset on 1 February. Local labs on your own computer have no limit.\n"},
		{"fair_use no date", `{"error":"fair_use_reached"}`, quotaJSON("out", 360000, 360000, 0, `"soft_cap_s":216000,"hard_cap_s":360000,`),
			"They reset on 1 February."},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := &fakeHosted{open: true, postCode: 403, postBody: c.body, meExtra: c.me}
			e := hostedEnv(t, f)
			err := e.run(t, "start", "--hosted", "white/a")
			if !errors.Is(err, ErrNotReady) || !strings.Contains(e.out.String(), c.want) {
				t.Errorf("%v %q, want %q", err, e.out, c.want)
			}
			if f.polls != 0 || strings.Contains(e.out.String(), "Starting a hosted lab") {
				t.Errorf("start went on: %q", e.out)
			}
		})
	}
}
