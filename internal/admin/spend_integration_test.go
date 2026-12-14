//go:build integration

package admin_test

import (
	"net/http"
	"strconv"
	"strings"
	"testing"
)

// The exam spend alarm (design 3.14, R87) against the real database: the count, the banner on A1 and A3, the tokens.

const monthStart = "date_trunc('month', now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC'"

func examSecondsAsOwner(t *testing.T) int64 {
	t.Helper()
	n, err := strconv.ParseInt(psqlAsOwner(t, "SELECT coalesce(sum(coalesce(seconds, extract(epoch FROM now() - started_at)::bigint)), 0) FROM hosted_sessions "+
		"WHERE counted_as = 'exam' AND started_at >= "+monthStart), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func examTokensAsOwner(t *testing.T) (in, out int64) {
	t.Helper()
	f := strings.Split(psqlAsOwner(t, "SELECT coalesce(sum(tokens_in), 0) || ' ' || coalesce(sum(tokens_out), 0) FROM ai_reviews "+
		"WHERE item_id LIKE 'exam:%' AND created_at >= "+monthStart), " ")
	in, _ = strconv.ParseInt(f[0], 10, 64)
	out, _ = strconv.ParseInt(f[1], 10, 64)
	return in, out
}

// seedSpend adds two exam sessions this month (one closed at 2 hours, one open), a lab session and an exam session
// of last month, and exam, lab and old exam review rows. It returns the baseline hours (whole) and tokens before.
func seedSpend(t *testing.T) (baseH, tokIn, tokOut int64) {
	t.Helper()
	a, _ := seedLearners(t)
	clean := func() {
		psqlAsOwner(t, "DELETE FROM hosted_sessions WHERE learner_id = '"+a+"'")
		psqlAsOwner(t, "DELETE FROM ai_reviews WHERE learner_id = '"+a+"'")
	}
	clean()
	t.Cleanup(clean)
	baseH = examSecondsAsOwner(t) / 3600
	tokIn, tokOut = examTokensAsOwner(t)
	ses := func(started, ended, secs, as string) {
		psqlAsOwner(t, "INSERT INTO hosted_sessions (org_id, learner_id, started_at, ended_at, seconds, counted_as) SELECT org_id, id, "+
			started+", "+ended+", "+secs+", '"+as+"' FROM learners WHERE id = '"+a+"'")
	}
	ses(monthStart+" + interval '1 minute'", monthStart+" + interval '2 hours 1 minute'", "7200", "exam")
	ses("greatest("+monthStart+", now() - interval '1 hour')", "NULL", "NULL", "exam")
	ses(monthStart+" + interval '1 minute'", monthStart+" + interval '10 hours 1 minute'", "14400", "allowance")
	ses(monthStart+" - interval '3 days'", monthStart+" - interval '3 days' + interval '4 hours'", "14400", "exam")
	rev := func(item, created string, in, out int) {
		psqlAsOwner(t, "INSERT INTO ai_reviews (org_id, learner_id, item_id, created_at, submit_count, model, tokens_in, tokens_out, outcome) SELECT org_id, id, '"+
			item+"', "+created+", 1, 'standin', "+strconv.Itoa(in)+", "+strconv.Itoa(out)+", 'ok' FROM learners WHERE id = '"+a+"'")
	}
	rev("exam:zz-it-role", "now()", 100, 40)
	rev("exam:zz-it-role", "now()", 11, 5)
	rev("zz-it-role/t-one", "now()", 7000, 3000)
	rev("exam:zz-it-role", monthStart+" - interval '2 days'", 5000, 2000)
	return baseH, tokIn, tokOut
}

func TestSpendBannerAtAndOverTheAlarmAndTheTokenTotal(t *testing.T) {
	baseH, tokIn, tokOut := seedSpend(t)
	b := signedInBrowser(t)
	for _, tc := range []struct {
		name   string
		alarm  int64
		banner bool
	}{
		{"at or over", baseH + 2, true},
		{"below, with lab and last month sessions not counted", baseH + 5, false},
		{"off", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			flagState(t, map[string]string{"exam_spend_alarm_h": strconv.FormatInt(tc.alarm, 10)})
			for _, p := range []string{"/review", "/flags"} {
				_, body := b.admin(http.MethodGet, p)
				if got := strings.Contains(body, "Exam machines used"); got != tc.banner {
					t.Errorf("%s: banner = %v, want %v", p, got, tc.banner)
				}
				if tc.banner && !strings.Contains(body, "hours this month, over the alarm at "+strconv.FormatInt(tc.alarm, 10)+".") {
					t.Errorf("%s: banner text: %s", p, body)
				}
				if want := "Exam reviewer tokens this month: " + strconv.FormatInt(tokIn+111, 10) + " in, " + strconv.FormatInt(tokOut+45, 10) + " out."; !strings.Contains(body, want) {
					t.Errorf("%s: want %q in %s", p, want, body)
				}
			}
		})
	}
}
