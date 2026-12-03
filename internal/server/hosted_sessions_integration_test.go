//go:build integration

package server_test

import (
	"os"
	"strings"
	"testing"
	"time"
)

// hostedLearner is machinesLearner with an address, so E4 has somewhere to go.
func hostedLearner(t *testing.T) string {
	t.Helper()
	l := machinesLearner(t)
	asOwner(t, "UPDATE learners SET email = 'hosted-it@example.test' WHERE id = '"+l+"'")
	clean := func() { asOwner(t, "DELETE FROM email_outbox WHERE kind = 'E4' AND ref LIKE '"+l+":%'") }
	clean()
	t.Cleanup(clean)
	return l
}

// session inserts a session of the learner; ended is an SQL expression for ended_at (empty for an open one).
func session(t *testing.T, l, machine, started, ended string) {
	t.Helper()
	started = "(" + started + ")"
	cols, vals := "org_id, learner_id, machine_id, started_at", "org_id, id, "+machine+", "+started
	if ended != "" {
		ended = "(" + ended + ")"
		cols += ", ended_at, seconds"
		vals += ", " + ended + ", extract(epoch FROM " + ended + " - " + started + ")::int"
	}
	asOwner(t, "INSERT INTO hosted_sessions ("+cols+") SELECT "+vals+" FROM learners WHERE id = '"+l+"'")
}

// skipNearMonthStart skips a test whose sessions reach back hours from now: in the first hours of a UTC month they
// would land in the month before.
func skipNearMonthStart(t *testing.T) {
	t.Helper()
	if n := time.Now().UTC(); n.Day() == 1 && n.Hour() < 10 {
		t.Skip("sessions reaching back from now would fall in the previous month")
	}
}

func outboxRefs(t *testing.T, l string) string {
	t.Helper()
	return asOwner(t, "SELECT coalesce(string_agg(substr(ref, 46), ',' ORDER BY ref), '') FROM email_outbox WHERE kind = 'E4' AND ref LIKE '"+l+":%'")
}

func TestHostedSessionsFlagsSeeded(t *testing.T) {
	got := asOwner(t, "SELECT string_agg(key || '=' || value::text, ',' ORDER BY key) FROM system_flags WHERE key IN "+
		"('free_hosted_h','supporter_soft_cap_h','supporter_hard_cap_h')")
	if want := "free_hosted_h=10,supporter_hard_cap_h=100,supporter_soft_cap_h=60"; got != want {
		t.Fatalf("flags: %q, want %q", got, want)
	}
}

func TestHostedSessionsChecks(t *testing.T) {
	l := hostedLearner(t)
	m := "(SELECT id FROM machines WHERE learner_id = '" + l + "')"
	asOwner(t, machineSQL(l, "kind, item_id, state", "'lab', 'a/b', 'ready'"))
	ins := func(cols, vals string) string {
		return "INSERT INTO hosted_sessions (org_id, learner_id, machine_id, started_at, " + cols + ") SELECT org_id, id, " + m + ", now(), " + vals + " FROM learners WHERE id = '" + l + "'"
	}
	rejects(t, "ended without seconds", ins("ended_at", "now()"), "hosted_sessions_closed_together")
	rejects(t, "seconds without ended", ins("seconds", "5"), "hosted_sessions_closed_together")
	rejects(t, "ended before started", ins("ended_at, seconds", "now() - interval '1 hour', 0"), "hosted_sessions_ended_after_start")
	rejects(t, "negative seconds", ins("ended_at, seconds", "now() + interval '1 second', -1"), "hosted_sessions_seconds_check")
	rejects(t, "over 4 hours", ins("ended_at, seconds", "now() + interval '1 second', 14401"), "hosted_sessions_seconds_check")
	rejects(t, "bad counted_as", ins("counted_as", "'gift'"), "hosted_sessions_counted_as_check")
	rejects(t, "pack_id without pack", ins("pack_id", "gen_random_uuid()"), "hosted_sessions_pack_id_with_pack")
	asOwner(t, ins("counted_as, pack_id", "'pack', gen_random_uuid()"))
	asOwner(t, "DELETE FROM hosted_sessions")
	asOwner(t, ins("ended_at, seconds", "now() + interval '4 hours', 14400"))
}

func TestHostedSessionsOneOpenPerMachine(t *testing.T) {
	l := hostedLearner(t)
	id := strings.Fields(asOwner(t, machineSQL(l, "kind, item_id, state", "'lab', 'a/b', 'ready'")+" RETURNING id"))[0]
	q := "INSERT INTO hosted_sessions (org_id, learner_id, machine_id, started_at) SELECT org_id, id, '" + id + "', now() FROM learners WHERE id = '" + l + "'"
	asOwner(t, q)
	rejects(t, "second open session", q, "hosted_sessions_one_open_idx")
	asOwner(t, "UPDATE hosted_sessions SET ended_at = now(), seconds = 0")
	asOwner(t, q)
}

// The session survives its machine row (prune_machines) and goes with the learner.
func TestHostedSessionsMachineSetNullLearnerCascade(t *testing.T) {
	l := hostedLearner(t)
	id := strings.Fields(asOwner(t, machineSQL(l, "kind, item_id, state, end_reason, ended_at", "'lab', 'a/b', 'destroyed', 'stopped', now()")+" RETURNING id"))[0]
	session(t, l, "'"+id+"'", "now() - interval '1 hour'", "now()")
	asOwner(t, "DELETE FROM machines WHERE id = '"+id+"'")
	if got := asOwner(t, "SELECT count(*) || '/' || count(machine_id) FROM hosted_sessions"); got != "1/0" {
		t.Fatalf("after machine delete: %q", got)
	}
	asOwner(t, "DELETE FROM learners WHERE id = '"+l+"'")
	if got := asOwner(t, "SELECT count(*) FROM hosted_sessions"); got != "0" {
		t.Fatalf("after learner delete: %q", got)
	}
}

// The trigger closes the open session when the machine leaves ready or running for stopping, destroyed or failed.
func TestCloseTriggerClosesOnEnding(t *testing.T) {
	for _, c := range []struct{ from, set string }{
		{"ready", "state = 'stopping', end_reason = 'stopped'"},
		{"running", "state = 'stopping', end_reason = 'idle'"},
		{"ready", "state = 'destroyed', end_reason = 'canceled', ended_at = now()"},
		{"running", "state = 'failed', end_reason = 'lost', ended_at = now()"},
	} {
		t.Run(c.from+"/"+c.set, func(t *testing.T) {
			l := hostedLearner(t)
			id := strings.Fields(asOwner(t, machineSQL(l, "kind, item_id, state", "'lab', 'a/b', '"+c.from+"'")+" RETURNING id"))[0]
			session(t, l, "'"+id+"'", "now() - interval '30 minutes'", "")
			asOwner(t, "UPDATE machines SET "+c.set+" WHERE id = '"+id+"'")
			got := asOwner(t, "SELECT (ended_at IS NOT NULL) || '/' || (seconds BETWEEN 1799 AND 1805) || '/' || (updated_at >= ended_at - interval '1 second') FROM hosted_sessions")
			if got != "true/true/true" {
				t.Fatalf("closed session: %q", got)
			}
		})
	}
}

func TestCloseTriggerIsANoOpOtherwise(t *testing.T) {
	l := hostedLearner(t)
	id := strings.Fields(asOwner(t, machineSQL(l, "kind, item_id, state", "'lab', 'a/b', 'ready'")+" RETURNING id"))[0]
	session(t, l, "'"+id+"'", "now() - interval '5 minutes'", "")
	open := func() string { return asOwner(t, "SELECT count(*) FROM hosted_sessions WHERE ended_at IS NULL") }
	asOwner(t, "UPDATE machines SET state = 'running', last_activity_at = now() WHERE id = '"+id+"'")
	asOwner(t, "UPDATE machines SET quota_ends_at = now() + interval '1 hour', updated_at = now() WHERE id = '"+id+"'")
	if got := open(); got != "1" {
		t.Fatalf("open after ready to running and plain updates: %q", got)
	}
	// Another machine's ending leaves this session alone.
	other := strings.Fields(asOwner(t, "INSERT INTO machines (kind, state) VALUES ('lab', 'warm') RETURNING id"))[0]
	asOwner(t, "UPDATE machines SET state = 'stopping', end_reason = 'rotated' WHERE id = '"+other+"'")
	if got := open(); got != "1" {
		t.Fatalf("open after another machine ended: %q", got)
	}
	// A machine with no session ends without error.
	asOwner(t, "UPDATE machines SET state = 'stopping', end_reason = 'stopped' WHERE id = '"+id+"'")
	if got := open(); got != "0" {
		t.Fatalf("open after the machine ended: %q", got)
	}
}

// A started_at ahead of the database clock gives 0 seconds, and the ending UPDATE still succeeds.
func TestCloseTriggerClockSkew(t *testing.T) {
	l := hostedLearner(t)
	id := strings.Fields(asOwner(t, machineSQL(l, "kind, item_id, state", "'lab', 'a/b', 'running'")+" RETURNING id"))[0]
	session(t, l, "'"+id+"'", "now() + interval '1 hour'", "")
	asOwner(t, "UPDATE machines SET state = 'stopping', end_reason = 'quota' WHERE id = '"+id+"'")
	if got := asOwner(t, "SELECT (ended_at = started_at) || '/' || seconds FROM hosted_sessions"); got != "true/0" {
		t.Fatalf("skewed session: %q", got)
	}
	if got := asOwner(t, "SELECT state FROM machines WHERE id = '"+id+"'"); got != "stopping" {
		t.Fatalf("machine: %q", got)
	}
}

// A session left open past the 4 hour CHECK still ends: seconds clamp to 14400 and ended_at stays the real end.
func TestCloseTriggerClampsLongSession(t *testing.T) {
	l := hostedLearner(t)
	id := strings.Fields(asOwner(t, machineSQL(l, "kind, item_id, state", "'lab', 'a/b', 'running'")+" RETURNING id"))[0]
	session(t, l, "'"+id+"'", "now() - interval '9 hours'", "")
	asOwner(t, "UPDATE machines SET state = 'stopping', end_reason = 'stopped' WHERE id = '"+id+"'")
	if got := asOwner(t, "SELECT seconds || '/' || (ended_at - started_at > interval '8 hours 59 minutes') FROM hosted_sessions"); got != "14400/true" {
		t.Fatalf("long session: %q", got)
	}
}

// The trigger and E4 run as dojo_api, with exactly the columns the migration grants.
func TestCloseTriggerRunsAsAPIAndQueuesE4(t *testing.T) {
	skipNearMonthStart(t)
	l := hostedLearner(t)
	id := strings.Fields(asOwner(t, machineSQL(l, "kind, item_id, state", "'lab', 'a/b', 'running'")+" RETURNING id"))[0]
	session(t, l, "NULL", "now() - interval '9 hours'", "now() - interval '5 hours'")
	session(t, l, "NULL", "now() - interval '5 hours'", "now() - interval '1 hour'")
	session(t, l, "'"+id+"'", "now() - interval '1 hour'", "")
	pw := envExample(t, "DOJO_API_DB_PASSWORD")
	if out, err := psqlAs(t, "dojo_api", pw, "UPDATE machines SET state = 'stopping', end_reason = 'stopped', updated_at = now() WHERE id = '"+id+"'"); err != nil {
		t.Fatalf("stop as dojo_api: %v %s", err, out)
	}
	if got := outboxRefs(t, l); got != "80" {
		t.Fatalf("E4 after 9 h: %q", got)
	}
}

func TestQueueHoursMailThresholds(t *testing.T) {
	l := hostedLearner(t)
	call := func(at string) { asOwner(t, "SELECT queue_hours_mail('"+l+"', "+at+")") }
	// A session lasts at most 4 hours (the CHECK), so the month's time goes in as 4 hour pieces.
	setUsed := func(s int) {
		asOwner(t, "DELETE FROM hosted_sessions")
		const month = "date_trunc('month', now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC'"
		for at := 0; s > 0; at, s = at+14400, s-14400 {
			n := min(s, 14400)
			session(t, l, "NULL", month+" + interval '"+itoa(at)+" seconds'", month+" + interval '"+itoa(at+n)+" seconds'")
		}
	}
	for _, c := range []struct {
		used int
		want string
	}{
		{28799, ""},
		{28800, "80"},
		{35940, "80"},
		{35941, "100,80"},
		{36000, "100,80"},
	} {
		setUsed(c.used)
		call("now()")
		call("now()")
		if got := outboxRefs(t, l); got != c.want {
			t.Fatalf("used %d: %q, want %q", c.used, got, c.want)
		}
	}
	// Straight to 100: only 100 is queued.
	asOwner(t, "DELETE FROM email_outbox WHERE kind = 'E4' AND ref LIKE '"+l+":%'")
	setUsed(36000)
	call("now()")
	if got := outboxRefs(t, l); got != "100" {
		t.Fatalf("straight to 100: %q", got)
	}
	if got := asOwner(t, "SELECT ref = learner_id || ':' || to_char(now() AT TIME ZONE 'UTC', 'YYYY-MM') || ':100' FROM email_outbox WHERE ref LIKE '"+l+":%'"); got != "t" {
		t.Fatalf("ref shape: %q", got)
	}
	// The mail worker may already have sent and scrubbed the row.
	if got := asOwner(t, "SELECT CASE WHEN sent_at IS NULL THEN coalesce(to_address, '') ELSE 'sent' END FROM email_outbox WHERE ref LIKE '"+l+":%'"); got != "hosted-it@example.test" && got != "sent" {
		t.Fatalf("address copied: %q", got)
	}
}

func TestQueueHoursMailRules(t *testing.T) {
	skipNearMonthStart(t)
	l := hostedLearner(t)
	call := func(at string) { asOwner(t, "SELECT queue_hours_mail('"+l+"', "+at+")") }
	t.Cleanup(func() { asOwner(t, "UPDATE system_flags SET value = '10'::jsonb WHERE key = 'free_hosted_h'") })

	t.Run("open sessions count up to now", func(t *testing.T) {
		asOwner(t, "DELETE FROM hosted_sessions")
		session(t, l, "NULL", "now() - interval '2 hours'", "")
		call("now()")
		if got := outboxRefs(t, l); got != "" {
			t.Fatalf("2 h open: %q", got)
		}
		asOwner(t, "UPDATE hosted_sessions SET started_at = now() - interval '9 hours'")
		call("now()")
		if got := outboxRefs(t, l); got != "80" {
			t.Fatalf("9 h open: %q", got)
		}
	})
	t.Run("only the month of at, and only allowance", func(t *testing.T) {
		asOwner(t, "DELETE FROM hosted_sessions")
		asOwner(t, "DELETE FROM email_outbox WHERE kind = 'E4' AND ref LIKE '"+l+":%'")
		session(t, l, "NULL", "timestamptz '2026-01-10 12:00+00'", "timestamptz '2026-01-10 16:00+00'")
		session(t, l, "NULL", "timestamptz '2026-01-10 16:00+00'", "timestamptz '2026-01-10 20:00+00'")
		session(t, l, "NULL", "timestamptz '2026-01-31 23:00+00'", "timestamptz '2026-01-31 23:30+00'")
		session(t, l, "NULL", "timestamptz '2026-02-01 00:00+00'", "timestamptz '2026-02-01 03:00+00'")
		asOwner(t, "INSERT INTO hosted_sessions (org_id, learner_id, started_at, ended_at, seconds, counted_as) "+
			"SELECT org_id, id, timestamptz '2026-01-05 00:00+00', timestamptz '2026-01-05 03:00+00', 10800, 'exam' FROM learners WHERE id = '"+l+"'")
		call("timestamptz '2026-02-15 00:00+00'")
		if got := outboxRefs(t, l); got != "" {
			t.Fatalf("February (3 h): %q", got)
		}
		call("timestamptz '2026-01-20 00:00+00'")
		if got := asOwner(t, "SELECT ref FROM email_outbox WHERE ref LIKE '"+l+":%'"); !strings.HasSuffix(got, ":2026-01:80") {
			t.Fatalf("January (8.5 h, exam excluded): %q", got)
		}
	})
	t.Run("no address", func(t *testing.T) {
		asOwner(t, "DELETE FROM hosted_sessions")
		asOwner(t, "DELETE FROM email_outbox WHERE kind = 'E4' AND ref LIKE '"+l+":%'")
		session(t, l, "NULL", "now() - interval '9 hours'", "now() - interval '5 hours'")
		session(t, l, "NULL", "now() - interval '5 hours'", "now() - interval '1 hour'")
		asOwner(t, "UPDATE learners SET email = NULL WHERE id = '"+l+"'")
		call("now()")
		if got := outboxRefs(t, l); got != "" {
			t.Fatalf("no address: %q", got)
		}
		asOwner(t, "UPDATE learners SET email = 'hosted-it@example.test' WHERE id = '"+l+"'")
	})
	for _, v := range []string{"0", "'\"ten\"'", "'null'", "'-5'", "'1.5'", "'true'"} {
		t.Run("flag "+v, func(t *testing.T) {
			val := v
			if !strings.HasPrefix(v, "'") {
				val = "'" + v + "'"
			}
			asOwner(t, "UPDATE system_flags SET value = "+val+"::jsonb WHERE key = 'free_hosted_h'")
			call("now()")
			if got := outboxRefs(t, l); got != "" {
				t.Fatalf("flag %s queued %q", v, got)
			}
		})
	}
	t.Run("missing flag", func(t *testing.T) {
		asOwner(t, "DELETE FROM system_flags WHERE key = 'free_hosted_h'")
		t.Cleanup(func() {
			asOwner(t, "INSERT INTO system_flags (key, value) VALUES ('free_hosted_h', '10'::jsonb) ON CONFLICT (key) DO UPDATE SET value = '10'::jsonb")
		})
		call("now()")
		if got := outboxRefs(t, l); got != "" {
			t.Fatalf("missing flag queued %q", got)
		}
	})
}

func TestPruneHostedSessionsKeepsThirteenMonths(t *testing.T) {
	l := hostedLearner(t)
	session(t, l, "NULL", "now() - interval '13 months 1 day'", "now() - interval '13 months 1 day' + interval '1 hour'")
	session(t, l, "NULL", "now() - interval '12 months 29 days'", "now() - interval '12 months 29 days' + interval '1 hour'")
	if got := asOwner(t, "SELECT prune_hosted_sessions()"); got != "1" {
		t.Fatalf("first prune: %q", got)
	}
	if got := asOwner(t, "SELECT prune_hosted_sessions()"); got != "0" {
		t.Fatalf("second prune: %q", got)
	}
	if got := asOwner(t, "SELECT count(*) FROM hosted_sessions"); got != "1" {
		t.Fatalf("rows kept: %q", got)
	}
	for _, role := range []string{"dojo_api", "dojo_admin", "public"} {
		if got := asOwner(t, "SELECT has_function_privilege('"+role+"', 'prune_hosted_sessions()', 'EXECUTE')"); got != "f" {
			t.Fatalf("%s can execute prune_hosted_sessions(): %q", role, got)
		}
	}
	nightly, err := os.ReadFile("../../db/jobs/nightly.sql")
	if err != nil || !strings.Contains(string(nightly), "SELECT prune_hosted_sessions()") {
		t.Fatalf("nightly.sql does not call prune_hosted_sessions(): %v", err)
	}
}
