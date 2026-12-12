//go:build integration

package server_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/kibanyadev/dojo/internal/server/repo"
)

// quotaLearner is the labFixture learner "ada" with an address (so E4 has somewhere to go) and a clean slate.
func quotaLearner(t *testing.T, _ labUser) string {
	t.Helper()
	l := strings.Fields(asOwner(t, "UPDATE learners SET email = 'quota-it@example.test' WHERE github_id = 1001 RETURNING id"))[0]
	clean := func() {
		asOwner(t, "DELETE FROM hosted_sessions WHERE learner_id = '"+l+"'")
		asOwner(t, "DELETE FROM email_outbox WHERE kind = 'E4' AND ref LIKE '"+l+":%'")
	}
	clean()
	t.Cleanup(clean)
	return l
}

// usedSeconds replaces the learner's month with closed allowance sessions of at most 4 h (the CHECK) from the month start.
func usedSeconds(t *testing.T, l string, secs int) {
	t.Helper()
	asOwner(t, "DELETE FROM hosted_sessions WHERE learner_id = '"+l+"'")
	asOwner(t, "DELETE FROM email_outbox WHERE kind = 'E4' AND ref LIKE '"+l+":%'")
	const month = "date_trunc('month', now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC'"
	for i := 0; secs > 0; i++ {
		n := min(secs, 14000)
		asOwner(t, fmt.Sprintf("INSERT INTO hosted_sessions (org_id, learner_id, started_at, ended_at, seconds) SELECT org_id, id, %[1]s + interval '%[2]d hours', %[1]s + interval '%[2]d hours' + interval '%[3]d seconds', %[3]d FROM learners WHERE id = '%[4]s'", month, i*4, n, l))
		secs -= n
	}
}

func meQuota(t *testing.T, u labUser) map[string]any {
	t.Helper()
	code, body := u.c.call(http.MethodGet, "/v1/me", u.tok, nil)
	var m struct{ Quota map[string]any }
	if code != 200 || json.Unmarshal([]byte(body), &m) != nil || m.Quota == nil {
		t.Fatalf("me: %d %s", code, body)
	}
	return m.Quota
}

// The month sum, the states and the 60 second line agree between GET /v1/me, POST /v1/labs and E4's SQL function.
func TestQuotaMeAndStartAgreeWithE4(t *testing.T) {
	hostedLabs(t, 10, 8)
	ada := labFixture(t, "ada")["ada"]
	l := quotaLearner(t, ada)
	nextMonth := strings.TrimSpace(asOwner(t, "SELECT to_char(date_trunc('month', now() AT TIME ZONE 'UTC') + interval '1 month', 'YYYY-MM-DD\"T\"HH24:MI:SS\"Z\"')"))
	for _, c := range []struct {
		name     string
		used     int
		state    string
		left     float64
		e4       string
		accepted bool
	}{
		{"nothing used", 0, "ok", 36000, "", true},
		{"80 percent", 28800, "low", 7200, "80", true},
		{"exactly 60 s left", 35940, "low", 60, "80", true},
		{"59 s left", 35941, "out", 59, "100", false},
		{"all used", 36000, "out", 0, "100", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			asOwner(t, "DELETE FROM machines")
			usedSeconds(t, l, c.used)
			q := meQuota(t, ada)
			if q["state"] != c.state || q["left_s"] != c.left || q["used_s"] != float64(c.used) || q["allowance_s"] != float64(36000) ||
				q["plan"] != "free" || q["pack_left_s"] != float64(0) || q["soft_cap_s"] != nil || q["hard_cap_s"] != nil || q["resets_at"] != nextMonth {
				t.Fatalf("quota: %v", q)
			}
			asOwner(t, "SELECT queue_hours_mail('"+l+"', now())")
			if got := outboxRefs(t, l); got != c.e4 {
				t.Fatalf("E4 %q, want %q", got, c.e4)
			}
			code, m := ada.start("foundations/a", "")
			if c.accepted && code != 202 || !c.accepted && (code != 403 || m["error"] != "hours_used" || m["resets_at"] != nextMonth) {
				t.Fatalf("start: %d %v", code, m)
			}
		})
	}
}

// A repeat of the active start is not a start: it answers 200 even when the hours ran out in between.
func TestQuotaRepeatStartIsNotRefused(t *testing.T) {
	hostedLabs(t, 10, 8)
	ada := labFixture(t, "ada")["ada"]
	l := quotaLearner(t, ada)
	if code, _ := ada.start("foundations/a", ""); code != 202 {
		t.Fatal(code)
	}
	usedSeconds(t, l, 36000)
	if code, _ := ada.start("foundations/a", ""); code != 200 {
		t.Fatalf("repeat: %d", code)
	}
}

// A flag that is missing or malformed reads as 0 hours, so starts stop (R34), like queue_hours_mail.
func TestQuotaMalformedFlagStopsStarts(t *testing.T) {
	hostedLabs(t, 10, 8)
	ada := labFixture(t, "ada")["ada"]
	quotaLearner(t, ada)
	t.Cleanup(func() { asOwner(t, "UPDATE system_flags SET value = '10'::jsonb WHERE key = 'free_hosted_h'") })
	for _, v := range []string{`'"10"'`, `'10.5'`, `'-1'`, `'null'`, `'10000'`} {
		asOwner(t, "UPDATE system_flags SET value = "+v+"::jsonb WHERE key = 'free_hosted_h'")
		if q := meQuota(t, ada); q["allowance_s"] != float64(0) || q["state"] != "out" {
			t.Fatalf("%s: %v", v, q)
		}
		if code, m := ada.start("foundations/a", ""); code != 403 || m["error"] != "hours_used" {
			t.Fatalf("%s: %d %v", v, code, m)
		}
	}
}

// R33: a session counts entirely in the UTC month of its started_at; QuotaEndsAt is started_at plus the seconds left.
func TestQuotaMonthBoundaryAndEndsAt(t *testing.T) {
	l := machinesLearner(t)
	ctx := context.Background()
	conn := apiConn(t)
	asOwner(t, "INSERT INTO hosted_sessions (org_id, learner_id, started_at, ended_at, seconds) SELECT org_id, id, "+
		"'2027-01-31 23:59:00+00', '2027-02-01 00:59:00+00', 3600 FROM learners WHERE id = '"+l+"'")
	asOwner(t, "INSERT INTO hosted_sessions (org_id, learner_id, started_at, ended_at, seconds) SELECT org_id, id, "+
		"'2027-02-01 00:00:00+00', '2027-02-01 00:10:00+00', 600 FROM learners WHERE id = '"+l+"'")
	id := machineUUID(t, l)
	for _, c := range []struct {
		at, month string
		used      int64
		resets    string
	}{
		{"2027-01-15T12:00:00Z", "2027-01", 3600, "2027-02-01T00:00:00Z"},
		{"2027-01-31T23:59:59Z", "2027-01", 3600, "2027-02-01T00:00:00Z"},
		{"2027-02-01T00:00:00Z", "2027-02", 600, "2027-03-01T00:00:00Z"},
		{"2027-03-10T00:00:00Z", "2027-03", 0, "2027-04-01T00:00:00Z"},
	} {
		at, _ := time.Parse(time.RFC3339, c.at)
		q, err := repo.ReadQuota(ctx, conn, id, at)
		if err != nil || q.Month != c.month || q.UsedS != c.used || q.ResetsAt.Format(time.RFC3339) != c.resets || q.LeftS != 36000-c.used {
			t.Fatalf("%s: %+v %v", c.at, q, err)
		}
		end, err := repo.QuotaEndsAt(ctx, conn, id, at)
		if want := at.Add(time.Duration(36000-c.used) * time.Second); err != nil || !end.Equal(want) {
			t.Fatalf("%s ends %v, want %v: %v", c.at, end, want, err)
		}
	}
}

// R34: a running lab whose quota_ends_at has passed stops with `quota`, through the same ending update that closes
// its session. A row not yet due, a ready row, a row with no deadline and a tie with expiry are left or read expired.
func TestQuotaTimerStopsRunningLab(t *testing.T) {
	store := timerStore(t)
	ids := timerLearners(t, []string{"due", "later", "ready", "none", "tie"})
	const cols = "state, runner_id, instance_id, expires_at, quota_ends_at"
	past, future := "now() - interval '1 minute'", "now() + interval '30 minutes'"
	row := map[string]string{
		"due":   seedTimerRow(t, ids["due"], cols, "'running', gen_random_uuid(), 'inst-q-a', "+future+", "+past),
		"later": seedTimerRow(t, ids["later"], cols, "'running', gen_random_uuid(), 'inst-q-b', "+future+", "+future),
		"ready": seedTimerRow(t, ids["ready"], cols, "'ready', gen_random_uuid(), 'inst-q-c', "+future+", "+past),
		"none":  seedTimerRow(t, ids["none"], "state, runner_id, instance_id, expires_at", "'running', gen_random_uuid(), 'inst-q-d', "+future),
		"tie":   seedTimerRow(t, ids["tie"], cols, "'running', gen_random_uuid(), 'inst-q-e', "+past+", "+past),
	}
	asOwner(t, "INSERT INTO hosted_sessions (org_id, learner_id, machine_id, started_at) SELECT org_id, learner_id, id, now() - interval '5 minutes' FROM machines WHERE id = '"+row["due"]+"'")
	// The compose API's tick can hold a seeded row locked for a moment, so a pass may move fewer; retry until both moved.
	var ends []repo.TimerEnding
	for _, p := range timersUntil(t, store, 50, 2) {
		ends = append(ends, p...)
	}
	if len(ends) != 2 {
		t.Fatalf("moved %v, want 2", ends)
	}
	want := map[string]string{"due": "stopping/quota", "later": "running/", "ready": "ready/", "none": "running/", "tie": "stopping/expired"}
	for name, w := range want {
		if got := strings.TrimSpace(asOwner(t, "SELECT state || '/' || coalesce(end_reason, '') FROM machines WHERE id = '"+row[name]+"'")); got != w {
			t.Errorf("%s: %q, want %q", name, got, w)
		}
	}
	if got := strings.TrimSpace(asOwner(t, "SELECT (ended_at IS NOT NULL) || '/' || (seconds BETWEEN 299 AND 305) FROM hosted_sessions WHERE machine_id = '"+row["due"]+"'")); got != "true/true" {
		t.Errorf("session not closed by the ending: %s", got)
	}
	if ends, err := store.RunMachineTimers(context.Background(), 50); err != nil || len(ends) != 0 {
		t.Fatalf("second pass: %v %v", ends, err)
	}
}
