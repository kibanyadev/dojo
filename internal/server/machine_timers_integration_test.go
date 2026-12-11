//go:build integration

package server_test

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kibanyadev/dojo/internal/server"
	"github.com/kibanyadev/dojo/internal/server/repo"
)

const timersGH = 9040 // learners 9040..9059 belong to these tests

// timerStore opens the store under its own application name: the trigger below lets only this session end
// rows, so the compose API's own worker (it runs the same timers every second) never moves a seeded row.
func timerStore(t *testing.T) *repo.Store {
	t.Helper()
	asOwner(t, `CREATE OR REPLACE FUNCTION it_timers_only() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF current_setting('application_name') <> 'pr20-timers'
     AND OLD.state IN ('queued', 'preparing', 'ready', 'running') AND NEW.state IN ('stopping', 'failed', 'destroyed')
     AND EXISTS (SELECT 1 FROM learners WHERE id = OLD.learner_id AND github_id BETWEEN 9040 AND 9059) THEN
    RETURN NULL;
  END IF;
  RETURN NEW;
END $$`)
	asOwner(t, "DROP TRIGGER IF EXISTS it_timers_only ON machines")
	asOwner(t, "CREATE TRIGGER it_timers_only BEFORE UPDATE ON machines FOR EACH ROW EXECUTE FUNCTION it_timers_only()")
	t.Cleanup(func() { asOwner(t, "DROP TRIGGER IF EXISTS it_timers_only ON machines") })
	store, err := repo.Open(context.Background(), apiDBURL(t)+"&application_name=pr20-timers")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	return store
}

// timerLearners inserts one learner per name (the first suspended ones listed in suspended) and removes them,
// and so their machines, at the end. It returns name -> learner id.
func timerLearners(t *testing.T, names []string, suspended ...string) map[string]string {
	t.Helper()
	quietMachines(t)
	clean := func() {
		asOwner(t, "DELETE FROM machines")
		asOwner(t, fmt.Sprintf("DELETE FROM learners WHERE github_id BETWEEN %d AND %d", timersGH, timersGH+19))
	}
	clean()
	t.Cleanup(clean)
	out := map[string]string{}
	for i, n := range names {
		susp := "NULL"
		for _, s := range suspended {
			if s == n {
				susp = "now()"
			}
		}
		out[n] = strings.Fields(asOwner(t, fmt.Sprintf("INSERT INTO learners (org_id, github_id, github_login, username, age_confirmed_at, terms_accepted_at, terms_version, suspended_at) "+
			"SELECT id, %d, 'timers-%s', 'timers-%s', now(), now(), '2026-11-20', %s FROM orgs WHERE slug = 'public' RETURNING id", timersGH+i, n, n, susp)))[0]
	}
	return out
}

// seed inserts one lab row for the learner; every lab uses the seeded catalog's ticket.
func seedTimerRow(t *testing.T, l, cols, vals string) string {
	t.Helper()
	return strings.Fields(asOwner(t, machineSQL(l, "kind, item_id, "+cols, "'lab', 'support-l1/c', "+vals)+" RETURNING id"))[0]
}

// listenMachine opens one connection LISTENing to the learners' channels and returns a drain that reports every
// `machine` message since, as "<name>:<state>" sorted (other kinds are filtered out).
func listenMachine(t *testing.T, ids map[string]string) func() []string {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, apiDBURL(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(ctx) })
	byChan := map[string]string{}
	for name, id := range ids {
		ch := repo.LearnerChannel(machineUUID(t, id))
		byChan[ch] = name
		if _, err := conn.Exec(ctx, "LISTEN "+pgx.Identifier{ch}.Sanitize()); err != nil {
			t.Fatal(err)
		}
	}
	return func() []string {
		var got []string
		for {
			wctx, cancel := context.WithTimeout(ctx, 600*time.Millisecond)
			n, err := conn.WaitForNotification(wctx)
			cancel()
			if err != nil {
				sort.Strings(got)
				return got
			}
			var m struct{ Event, State string }
			if json.Unmarshal([]byte(n.Payload), &m) == nil && m.Event == "machine" {
				got = append(got, byChan[n.Channel]+":"+m.State)
			}
		}
	}
}

// Each timer moves its overdue rows and leaves the rest, a ready lab with a live deadline, a warm pool row past
// its own (the pool step rotates those), and a learner who is not suspended included; every change tells its
// owner, a queued row that left the line tells those behind it, and a second pass changes nothing. The timers run
// before the pool step in the same tick, so the overdue queued row fails instead of being admitted, while the two
// queued rows still in time are admitted once the line ahead has cleared.
func TestMachineTimers(t *testing.T) {
	// The queue rows below need the whole ceiling: no exam slots kept free (R51).
	asOwner(t, "UPDATE system_flags SET value = '0'::jsonb WHERE key = 'max_exam_machines'")
	t.Cleanup(func() { asOwner(t, "UPDATE system_flags SET value = '2'::jsonb WHERE key = 'max_exam_machines'") })
	freshCatalog(t)
	seedCatalog(t)
	store := timerStore(t)
	ids := timerLearners(t, []string{"expired", "running", "live", "prep", "prepok", "queue", "behind", "susp", "suspq", "late"}, "susp", "suspq")
	asOwner(t, "DELETE FROM events")
	t.Cleanup(func() { asOwner(t, "DELETE FROM events") })
	past, future := "now() - interval '1 minute'", "now() + interval '30 minutes'"
	inst := func(n string) string { return "gen_random_uuid(), 'inst-t-" + n + "'" }
	const live = "state, runner_id, instance_id, expires_at"
	row := map[string]string{
		"expired": seedTimerRow(t, ids["expired"], live, "'ready', "+inst("a")+", "+past),
		"running": seedTimerRow(t, ids["running"], live, "'running', "+inst("b")+", "+past),
		"live":    seedTimerRow(t, ids["live"], live, "'ready', "+inst("c")+", "+future),
		"prep":    seedTimerRow(t, ids["prep"], "state, step, runner_id, instance_id, expires_at", "'preparing', 'setup', "+inst("d")+", "+past),
		"prepok":  seedTimerRow(t, ids["prepok"], "state, step, runner_id, instance_id, expires_at", "'preparing', 'setup', "+inst("e")+", "+future),
		"queue":   seedTimerRow(t, ids["queue"], "state, queued_at, expires_at", "'queued', now() - interval '31 minutes', "+past),
		"behind":  seedTimerRow(t, ids["behind"], "state, queued_at, expires_at", "'queued', now() - interval '10 minutes', "+future),
		"susp":    seedTimerRow(t, ids["susp"], live, "'ready', "+inst("f")+", "+future),
		"suspq":   seedTimerRow(t, ids["suspq"], "state, queued_at, expires_at", "'queued', now() - interval '5 minutes', "+future),
		"late":    seedTimerRow(t, ids["late"], "state, queued_at, expires_at", "'queued', now() - interval '4 minutes', "+future),
	}
	pool := strings.Fields(asOwner(t, "INSERT INTO machines (kind, state, runner_id, instance_id, expires_at) VALUES ('lab', 'warm', gen_random_uuid(), 'inst-t-pool', now() - interval '1 minute') RETURNING id"))[0]
	drain := listenMachine(t, ids)

	// The whole worker tick: no runner is called (the quiet trigger keeps every lease away), so the timers, the
	// pool step after them and the events they owe are all it does. Only timer moves are counted.
	w := &server.MachineWorker{Store: store, Batch: 1}
	if n, err := w.Tick(context.Background()); err != nil || n != 6 {
		t.Fatalf("tick moved %d: %v", n, err)
	}
	want := map[string]string{
		"expired": "stopping/expired//false",
		"running": "stopping/expired//false",
		"live":    "ready///false",
		"prep":    "stopping/start_failed/preparing_timeout/false",
		"prepok":  "preparing///false",
		"queue":   "failed/queue_timeout//true",
		"behind":  "preparing///false",
		"susp":    "stopping/suspended//false",
		"suspq":   "destroyed/suspended//true",
		"late":    "preparing///false",
	}
	for name, w := range want {
		got := strings.TrimSpace(asOwner(t, "SELECT state || '/' || coalesce(end_reason, '') || '/' || coalesce(failure_detail, '') || '/' || (ended_at IS NOT NULL) FROM machines WHERE id = '"+row[name]+"'"))
		if got != w {
			t.Errorf("%s: %q, want %q", name, got, w)
		}
	}
	if got := strings.TrimSpace(asOwner(t, "SELECT state FROM machines WHERE id = '"+pool+"'")); got != "stopping" {
		t.Errorf("pool row: %s", got)
	}
	// A stopping row keeps its instance for the worker's destroy and is due at once; a direct ending has none.
	if got := strings.TrimSpace(asOwner(t, "SELECT count(*) FROM machines WHERE id IN ('"+row["expired"]+"', '"+row["prep"]+"', '"+row["susp"]+"') AND runner_id IS NOT NULL AND instance_id IS NOT NULL")); got != "3" {
		t.Errorf("stopping rows lost their instance: %s", got)
	}

	// "late" is queued behind both the suspended start and the queue timeout, so each transaction tells it; then
	// the pool step admits "behind" and "late".
	wantMsgs := []string{"behind:preparing", "behind:queued", "expired:stopping", "late:preparing", "late:queued", "late:queued", "prep:stopping", "queue:failed", "running:stopping", "susp:stopping", "suspq:ended"}
	if got := drain(); strings.Join(got, ",") != strings.Join(wantMsgs, ",") {
		t.Errorf("notifications %v, want %v", got, wantMsgs)
	}

	// R4: the two endings that never reach a destroy write their lab event, once each; the rest write none.
	ev := func(typ string) string {
		return strings.TrimSpace(asOwner(t, "SELECT count(*) || ':' || coalesce(string_agg(learner_id::text || ' ' || coalesce(payload->>'reason', '') || ' ' || coalesce(payload->>'detail', ''), ','), '') FROM events WHERE type = '"+typ+"'"))
	}
	if got := ev("lab.failed"); got != "1:"+ids["queue"]+" other queue_timeout" {
		t.Errorf("lab.failed: %s", got)
	}
	if got := ev("lab.stopped"); got != "1:"+ids["suspq"] {
		t.Errorf("lab.stopped: %s", got)
	}

	// Nothing is overdue now: a second pass moves and tells nobody.
	if ends, err := store.RunMachineTimers(context.Background(), 50); err != nil || len(ends) != 0 {
		t.Fatalf("second pass: %v %v", ends, err)
	}
	if got := drain(); len(got) != 0 {
		t.Errorf("second pass notified %v", got)
	}
}

// timersUntil runs passes of the timers until want rows have moved, and returns the rows of each pass. The
// compose API's own tick selects the same overdue rows FOR UPDATE SKIP LOCKED (its update is nullified by the
// trigger above, but the lock is held until its transaction ends), so a pass of the test can find them locked and
// move fewer or none. The rows stay overdue, so a later pass moves them; the wait is bounded.
func timersUntil(t *testing.T, store *repo.Store, limit, want int) [][]repo.TimerEnding {
	t.Helper()
	var passes [][]repo.TimerEnding
	total := 0
	deadline := time.Now().Add(10 * time.Second)
	for total < want {
		ends, err := store.RunMachineTimers(context.Background(), limit)
		if err != nil {
			t.Fatalf("pass %d: %v", len(passes), err)
		}
		passes, total = append(passes, ends), total+len(ends)
		if total < want {
			if time.Now().After(deadline) {
				t.Fatalf("timers moved %d of %d rows in 10s (passes %v): the rows stayed locked", total, want, passes)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	return passes
}

// A timer moves at most the batch it is given, oldest first; the rest wait for the next pass. A pass the API's
// lock made short is retried, so what is asserted is that no pass ever moves more than the batch, one pass
// moves exactly the batch (one at a time would never show it), and the rows end up moved once each.
func TestMachineTimersBatch(t *testing.T) {
	store := timerStore(t)
	ids := timerLearners(t, []string{"a", "b", "c"})
	for _, n := range []string{"a", "b", "c"} {
		seedTimerRow(t, ids[n], "state, runner_id, instance_id, expires_at", "'ready', gen_random_uuid(), 'inst-b-"+n+"', now() - interval '1 minute'")
	}
	seen := map[string]bool{}
	full := false
	for i, ends := range timersUntil(t, store, 2, 3) {
		if len(ends) > 2 {
			t.Fatalf("pass %d moved %d, over the batch of 2", i, len(ends))
		}
		full = full || len(ends) == 2
		for _, e := range ends {
			id := fmt.Sprint(e.ID.Bytes)
			if seen[id] {
				t.Fatalf("row %s moved twice", id)
			}
			seen[id] = true
		}
	}
	if !full || len(seen) != 3 {
		t.Fatalf("no pass moved the batch of 2, or %d rows moved, want 3", len(seen))
	}
	if ends, err := store.RunMachineTimers(context.Background(), 2); err != nil || len(ends) != 0 {
		t.Fatalf("pass after the batches moved %d: %v", len(ends), err)
	}
}

// A row another task holds locked is skipped, not waited for: two tasks never move the same row.
func TestMachineTimersSkipLockedRows(t *testing.T) {
	store := timerStore(t)
	ids := timerLearners(t, []string{"a"})
	id := seedTimerRow(t, ids["a"], "state, runner_id, instance_id, expires_at", "'ready', gen_random_uuid(), 'inst-l-a', now() - interval '1 minute'")
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, apiDBURL(t))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SELECT 1 FROM machines WHERE id = $1 FOR UPDATE", id); err != nil {
		t.Fatal(err)
	}
	if ends, err := store.RunMachineTimers(ctx, 50); err != nil || len(ends) != 0 {
		t.Fatalf("locked row moved: %v %v", ends, err)
	}
	_ = tx.Rollback(ctx)
	if ends, err := store.RunMachineTimers(ctx, 50); err != nil || len(ends) != 1 {
		t.Fatalf("freed row: %v %v", ends, err)
	}
}
