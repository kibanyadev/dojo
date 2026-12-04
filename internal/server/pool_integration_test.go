//go:build integration

package server_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kibanyadev/dojo/internal/server/repo"
)

// poolStore is the pool step as another API task would run it, on its own connections. The compose API runs
// the same step as application dojo-api; quietMachines keeps that one out of these tests, and this one is let
// through by its application name.
func poolStore(t *testing.T) *repo.Store {
	t.Helper()
	s, err := repo.Open(context.Background(), apiDBURL(t)+"&application_name=it-pool")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func balance(t *testing.T, s *repo.Store) repo.PoolResult {
	t.Helper()
	res, err := s.BalancePool(context.Background())
	if err != nil {
		t.Fatalf("balance pool: %v", err)
	}
	return res
}

func flag(t *testing.T, key, value string) {
	t.Helper()
	asOwner(t, "UPDATE system_flags SET value = '"+value+"'::jsonb WHERE key = '"+key+"'")
}

func count(t *testing.T, where string) string {
	t.Helper()
	return strings.TrimSpace(asOwner(t, "SELECT count(*) FROM machines WHERE "+where))
}

// poolLearners inserts n learners (github ids 9100 and up) and removes them, and their machines, at the end.
func poolLearners(t *testing.T, n int) []string {
	t.Helper()
	clean := func() {
		asOwner(t, "DELETE FROM machines")
		asOwner(t, "DELETE FROM learners WHERE github_id BETWEEN 9100 AND 9199")
	}
	clean()
	t.Cleanup(clean)
	ids := strings.Fields(asOwner(t, fmt.Sprintf("INSERT INTO learners (org_id, github_id, github_login, username, age_confirmed_at, terms_accepted_at, terms_version) "+
		"SELECT o.id, 9100 + g, 'pool-it-' || g, 'pool-it-' || g, now(), now(), '2026-11-20' FROM orgs o, generate_series(0, %d) g WHERE o.slug = 'public' "+
		"RETURNING id", n-1)))
	var out []string
	for _, f := range ids { // the command tag ("INSERT 0 n") follows the ids
		if len(f) == 36 {
			out = append(out, f)
		}
	}
	if len(out) != n {
		t.Fatalf("learners: %v", ids)
	}
	return out
}

// queued inserts a queued lab row for the learner, queued the given interval ago (the rank is (queued_at, id)).
func queued(t *testing.T, learner, ago string) string {
	t.Helper()
	return strings.Fields(asOwner(t, "INSERT INTO machines (org_id, learner_id, kind, item_id, state, queued_at, expires_at) "+
		"SELECT org_id, id, 'lab', 'foundations/a', 'queued', now() - interval '"+ago+"', now() + interval '30 minutes' FROM learners WHERE id = '"+learner+"' RETURNING id"))[0]
}

// destroyStopping stands in for the worker's destroy: it finishes every stopping row, freeing its ceiling slot.
func destroyStopping(t *testing.T) {
	t.Helper()
	asOwner(t, "UPDATE machines SET state = 'destroyed', ended_at = now(), runner_id = NULL, instance_id = NULL, private_ip = NULL WHERE state = 'stopping'")
}

// The refill keeps warm plus creating at warm_pool_size within max_concurrent_machines, with fresh runner ids,
// and does nothing while hosted labs are closed.
func TestPoolRefillsToSizeWithinTheCeiling(t *testing.T) {
	hostedLabs(t, 10, 8)
	s := poolStore(t)

	flag(t, "warm_pool_size", "3")
	if res := balance(t, s); res.Refilled != 3 {
		t.Fatalf("first refill: %+v", res)
	}
	got := strings.TrimSpace(asOwner(t, "SELECT count(*) || '/' || count(DISTINCT runner_id) || '/' || count(*) FILTER (WHERE learner_id IS NULL AND org_id IS NULL AND instance_id IS NULL) FROM machines WHERE state = 'creating'"))
	if got != "3/3/3" {
		t.Fatalf("creating rows (count/distinct runner ids/pool rows): %s", got)
	}
	if res := balance(t, s); res != (repo.PoolResult{}) {
		t.Fatalf("a full pool changed: %+v", res)
	}
	asOwner(t, "UPDATE machines SET state = 'warm', ready_at = now(), expires_at = now() + interval '1 hour', lease_until = NULL WHERE id IN (SELECT id FROM machines LIMIT 1)")
	if res := balance(t, s); res != (repo.PoolResult{}) {
		t.Fatalf("a warm row counts like a creating one: %+v", res)
	}

	// The ceiling wins over the pool size: 3 held of 4, so one more row and no more.
	flag(t, "warm_pool_size", "9")
	flag(t, "max_concurrent_machines", "4")
	if res := balance(t, s); res.Refilled != 1 {
		t.Fatalf("under the ceiling: %+v", res)
	}
	if n := count(t, "state IN ('creating', 'warm')"); n != "4" {
		t.Fatalf("pool rows: %s, want the ceiling 4", n)
	}

	flag(t, "hosted_labs_open", "false")
	flag(t, "max_concurrent_machines", "10")
	if res := balance(t, s); res.Refilled != 0 {
		t.Fatalf("closed hosted labs refilled: %+v", res)
	}
}

// A warm row past its hour is moved to stopping with end_reason rotated (R20) and replaced; while it is
// stopping it still holds a ceiling slot, so a full ceiling gets no replacement until it is gone.
func TestPoolReplacesAnExpiredWarmRow(t *testing.T) {
	hostedLabs(t, 10, 8)
	s := poolStore(t)
	flag(t, "warm_pool_size", "1")
	old := strings.Fields(asOwner(t, "INSERT INTO machines (kind, state, runner_id, instance_id, private_ip, ready_at, expires_at) "+
		"VALUES ('lab', 'warm', gen_random_uuid(), 'inst-old', '10.213.0.2', now() - interval '61 minutes', now() - interval '1 minute') RETURNING id"))[0]
	fresh := strings.Fields(asOwner(t, "INSERT INTO machines (kind, state, runner_id, instance_id, private_ip, ready_at, expires_at) "+
		"VALUES ('lab', 'warm', gen_random_uuid(), 'inst-new', '10.213.0.3', now(), now() + interval '1 hour') RETURNING id"))[0]

	if res := balance(t, s); res.Rotated != 1 || res.Refilled != 0 {
		t.Fatalf("one expired of two warm: %+v", res)
	}
	if got := machineRow(t, old); got != "stopping/rotated/false" {
		t.Fatalf("expired row: %s", got)
	}
	if got := strings.TrimSpace(asOwner(t, "SELECT state FROM machines WHERE id = '"+fresh+"'")); got != "warm" {
		t.Fatalf("usable row: %s", got)
	}

	// Only the expired one is left to count: it rotates and the refill makes its replacement.
	asOwner(t, "UPDATE machines SET state = 'stopping', end_reason = 'stopped' WHERE id = '"+fresh+"'")
	asOwner(t, "UPDATE machines SET state = 'destroyed', ended_at = now(), runner_id = NULL, instance_id = NULL, private_ip = NULL WHERE id IN ('"+old+"', '"+fresh+"')")
	asOwner(t, "INSERT INTO machines (kind, state, runner_id, instance_id, ready_at, expires_at) VALUES ('lab', 'warm', gen_random_uuid(), 'inst-old2', now() - interval '2 hours', now() - interval '1 hour')")
	if res := balance(t, s); res.Rotated != 1 || res.Refilled != 1 {
		t.Fatalf("expired and replaced: %+v", res)
	}
	if n := count(t, "state = 'creating'"); n != "1" {
		t.Fatalf("replacement: %s creating", n)
	}

	flag(t, "max_concurrent_machines", "1")
	asOwner(t, "DELETE FROM machines")
	asOwner(t, "INSERT INTO machines (kind, state, runner_id, instance_id, ready_at, expires_at) VALUES ('lab', 'warm', gen_random_uuid(), 'inst-solo', now() - interval '2 hours', now() - interval '1 hour')")
	if res := balance(t, s); res.Rotated != 1 || res.Refilled != 0 {
		t.Fatalf("a stopping row holds the only slot: %+v", res)
	}
}

// Cancel the running lab and its slot frees once the worker destroys it: the head is admitted, the learner
// is told, and everybody still queued is told their position moved. A stopping row frees nothing yet (R20).
func TestQueueAdmitsTheHeadWhenASlotFrees(t *testing.T) {
	hostedLabs(t, 1, 8)
	us := labFixture(t, "ada", "bob", "cy")
	if code, m := us["ada"].start("foundations/a", ""); code != 202 || labOf(t, m)["state"] != "preparing" {
		t.Fatalf("ada: %d %v", code, m)
	}
	_, m := us["bob"].start("foundations/a", "")
	bobLab := labOf(t, m)["id"].(string)
	_, m = us["cy"].start("foundations/a", "")
	cyLab := labOf(t, m)["id"].(string)
	bobS, cyS := openMachineStream(t, "bob"), openMachineStream(t, "cy")
	s := poolStore(t)

	if code, out := us["ada"].cancel(); code != 202 {
		t.Fatalf("cancel: %d %s", code, out)
	}
	if res := balance(t, s); res.Admitted != 0 {
		t.Fatalf("a stopping lab freed its slot: %+v", res)
	}
	destroyStopping(t)
	if res := balance(t, s); res.Admitted != 1 {
		t.Fatalf("slot free: %+v", res)
	}

	_, lab := us["bob"].current(t)
	if lab["state"] != "preparing" || lab["id"] != bobLab || lab["from_pool"] != false || lab["queue_position"] != nil {
		t.Fatalf("bob after admission: %v", lab)
	}
	if got := strings.TrimSpace(asOwner(t, "SELECT (runner_id IS NOT NULL) || ',' || coalesce(step, '-') || ',' || (assigned_at IS NOT NULL) || ',' || (expires_at - assigned_at BETWEEN interval '10 minutes' AND interval '10 minutes 5 seconds') FROM machines WHERE id = '"+bobLab+"'")); got != "true,-,true,true" {
		t.Fatalf("admitted row: %q", got)
	}
	if _, lab := us["cy"].current(t); lab["state"] != "queued" || lab["queue_position"] != float64(1) {
		t.Fatalf("cy after admission: %v", lab)
	}
	if got := machineEvents(bobS, 1500*time.Millisecond); len(got) != 1 || got[0] != `{"id":"`+bobLab+`","state":"preparing"}` {
		t.Fatalf("bob events: %v", got)
	}
	if got := machineEvents(cyS, 1500*time.Millisecond); len(got) != 1 || got[0] != `{"id":"`+cyLab+`","state":"queued"}` {
		t.Fatalf("cy events: %v", got)
	}
	if n := strings.TrimSpace(asOwner(t, "SELECT count(*) FROM events WHERE type = 'ticket.started'")); n != "3" {
		t.Fatalf("admission wrote an event: %s ticket.started, want the 3 from the starts", n)
	}
	if res := balance(t, s); res != (repo.PoolResult{}) {
		t.Fatalf("no room, nothing to do: %+v", res)
	}
}

// R19: the head takes the oldest usable warm machine, moved into its own row, and the pool row ends absorbed.
func TestQueueAdmissionAbsorbsAWarmMachine(t *testing.T) {
	hostedLabs(t, 10, 1)
	us := labFixture(t, "ada", "bob")
	warmRow(t, "inst-first", "10.213.0.3")
	if code, m := us["ada"].start("foundations/a", ""); code != 202 || labOf(t, m)["from_pool"] != true {
		t.Fatalf("ada: %d %v", code, m)
	}
	w := warmRow(t, "inst-second", "10.213.0.4")
	runner := strings.TrimSpace(asOwner(t, "SELECT runner_id FROM machines WHERE id = '"+w+"'"))
	_, m := us["bob"].start("foundations/a", "")
	bobLab := labOf(t, m)["id"].(string)
	if labOf(t, m)["state"] != "queued" {
		t.Fatalf("bob should wait for a free lab slot: %v", m)
	}
	s := poolStore(t)

	us["ada"].cancel()
	destroyStopping(t)
	if res := balance(t, s); res.Admitted != 1 {
		t.Fatalf("admit: %+v", res)
	}
	got := strings.TrimSpace(asOwner(t, "SELECT state || ',' || from_pool || ',' || runner_id || ',' || instance_id || ',' || host(private_ip) || ',' || step FROM machines WHERE id = '"+bobLab+"'"))
	if got != "preparing,true,"+runner+",inst-second,10.213.0.4,boot" {
		t.Fatalf("learner row: %q", got)
	}
	pool := strings.TrimSpace(asOwner(t, "SELECT state || ',' || end_reason || ',' || (ended_at IS NOT NULL) || ',' || (runner_id IS NULL) || ',' || (instance_id IS NULL) || ',' || (private_ip IS NULL) FROM machines WHERE id = '"+w+"'"))
	if pool != "destroyed,absorbed,true,true,true,true" {
		t.Fatalf("pool row: %q", pool)
	}
}

// An expired warm row is never absorbed: the head gets a fresh machine instead.
func TestQueueAdmissionSkipsAnExpiredWarmMachine(t *testing.T) {
	hostedLabs(t, 10, 8)
	ids := poolLearners(t, 1)
	s := poolStore(t)
	flag(t, "warm_pool_size", "0")
	row := queued(t, ids[0], "1 minute")
	asOwner(t, "INSERT INTO machines (kind, state, runner_id, instance_id, ready_at, expires_at) VALUES ('lab', 'warm', gen_random_uuid(), 'inst-stale', now() - interval '2 hours', now() - interval '1 minute')")
	if res := balance(t, s); res.Admitted != 1 || res.Rotated != 1 {
		t.Fatalf("admit and rotate: %+v", res)
	}
	got := strings.TrimSpace(asOwner(t, "SELECT from_pool || ',' || (runner_id IS NOT NULL) || ',' || coalesce(instance_id, '-') FROM machines WHERE id = '"+row+"'"))
	if got != "false,true,-" {
		t.Fatalf("admitted row: %q", got)
	}
}

// The head is the oldest queued_at, ties broken by id, and one is admitted per free slot, in that order.
func TestQueueAdmitsInQueuedAtThenIDOrder(t *testing.T) {
	hostedLabs(t, 1, 8)
	ids := poolLearners(t, 5)
	s := poolStore(t)
	flag(t, "warm_pool_size", "0")
	// Inserted out of order on purpose; the last two share one queued_at.
	queued(t, ids[0], "1 minute")
	queued(t, ids[1], "5 minutes")
	queued(t, ids[2], "3 minutes")
	tie := strings.TrimSpace(asOwner(t, "SELECT now() - interval '2 minutes'"))
	for _, l := range ids[3:] {
		asOwner(t, "INSERT INTO machines (org_id, learner_id, kind, item_id, state, queued_at, expires_at) "+
			"SELECT org_id, id, 'lab', 'foundations/a', 'queued', '"+tie+"'::timestamptz, now() + interval '30 minutes' FROM learners WHERE id = '"+l+"'")
	}
	order := strings.Fields(asOwner(t, "SELECT id FROM machines WHERE state = 'queued' ORDER BY queued_at, id"))
	if len(order) != 5 {
		t.Fatalf("queue: %v", order)
	}
	for i, want := range order {
		flag(t, "max_concurrent_machines", fmt.Sprint(i+1))
		if res := balance(t, s); res.Admitted != 1 {
			t.Fatalf("step %d: %+v", i, res)
		}
		if got := strings.Fields(asOwner(t, "SELECT id FROM machines WHERE state = 'preparing' ORDER BY assigned_at DESC, id LIMIT 1"))[0]; got != want {
			t.Fatalf("step %d admitted %s, want the head %s", i, got, want)
		}
	}
	if n := count(t, "state = 'queued'"); n != "0" {
		t.Fatalf("still queued: %s", n)
	}
}

// A head whose row is locked (a cancel in flight) is waited for, never skipped: the row behind it is not
// admitted ahead of it. Once the cancel commits the line moves on.
func TestQueueNeverSkipsALockedHead(t *testing.T) {
	hostedLabs(t, 1, 8)
	ids := poolLearners(t, 2)
	s := poolStore(t)
	flag(t, "warm_pool_size", "0")
	head := queued(t, ids[0], "2 minutes")
	behind := queued(t, ids[1], "1 minute")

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
	if _, err := tx.Exec(ctx, "SELECT 1 FROM machines WHERE id = $1 FOR UPDATE", head); err != nil {
		t.Fatal(err)
	}

	done := make(chan repo.PoolResult, 1)
	go func() {
		res, _ := s.BalancePool(ctx)
		done <- res
	}()
	select {
	case res := <-done:
		t.Fatalf("the step went past a locked head: %+v", res)
	case <-time.After(1500 * time.Millisecond):
	}
	if got := machineRow(t, behind); !strings.HasPrefix(got, "queued/") {
		t.Fatalf("the row behind the head was admitted: %s", got)
	}

	if _, err := tx.Exec(ctx, "UPDATE machines SET state = 'destroyed', end_reason = 'canceled', ended_at = now() WHERE id = $1", head); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the step stayed blocked after the cancel committed")
	}
	balance(t, s)
	if got := machineRow(t, behind); !strings.HasPrefix(got, "preparing/") || count(t, "state = 'preparing'") != "1" {
		t.Fatalf("after the cancel: %s", got)
	}
}

// Two API tasks ticking at once, many times over: the class 4 lock (R16) makes each count exact. Without it
// every tick reads the same empty pool and the same free ceiling, and the pool overfills and the ceiling is
// passed. Run the pool step from two stores, which are two tasks as far as Postgres can tell.
func TestPoolConcurrentTicksNeverOverfill(t *testing.T) {
	hostedLabs(t, 10, 8)
	stores := []*repo.Store{poolStore(t), poolStore(t)}
	run := func(calls int) (total repo.PoolResult) {
		var mu sync.Mutex
		var wg sync.WaitGroup
		gate := make(chan struct{})
		for i := 0; i < calls; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-gate
				res, err := stores[i%2].BalancePool(context.Background())
				if err != nil {
					t.Errorf("balance pool: %v", err)
				}
				mu.Lock()
				total.Rotated += res.Rotated
				total.Admitted += res.Admitted
				total.Refilled += res.Refilled
				mu.Unlock()
			}()
		}
		close(gate)
		wg.Wait()
		return total
	}

	flag(t, "warm_pool_size", "2")
	if got := run(8); got.Refilled != 2 || count(t, "state = 'creating'") != "2" {
		t.Fatalf("pool of 2 after 8 ticks: %+v, %s creating rows", got, count(t, "state = 'creating'"))
	}

	asOwner(t, "DELETE FROM machines")
	flag(t, "warm_pool_size", "0")
	flag(t, "max_concurrent_machines", "3")
	ids := poolLearners(t, 6)
	for i, l := range ids {
		queued(t, l, fmt.Sprintf("%d minutes", 10-i))
	}
	got := run(8)
	if got.Admitted != 3 || count(t, "state = 'preparing'") != "3" || count(t, "state = 'queued'") != "3" {
		t.Fatalf("ceiling of 3 after 8 ticks: %+v, preparing %s, queued %s", got, count(t, "state = 'preparing'"), count(t, "state = 'queued'"))
	}
	if n := strings.TrimSpace(asOwner(t, "SELECT count(DISTINCT runner_id) FROM machines WHERE state = 'preparing'")); n != "3" {
		t.Fatalf("admitted rows share runner ids: %s distinct", n)
	}
}

// Lab admission counts the free exam slots as taken (R51): with 2 of the 4 machines kept for exams, only two
// labs are admitted; lowering the slots lets the head of the line in, and an exam in use or in the exam pool
// takes its slot out of the free count rather than out of the labs' share a second time.
func TestLabAdmissionLeavesTheExamSlotsFree(t *testing.T) {
	hostedLabs(t, 4, 8)
	flag(t, "max_exam_machines", "2")
	us := labFixture(t, "ada", "bob", "cy")
	for _, name := range []string{"ada", "bob"} {
		if code, m := us[name].start("foundations/a", ""); code != 202 || labOf(t, m)["state"] != "preparing" {
			t.Fatalf("%s: %d %v", name, code, m)
		}
	}
	if code, m := us["cy"].start("foundations/a", ""); code != 202 || labOf(t, m)["state"] != "queued" {
		t.Fatalf("cy took an exam slot: %d %v", code, m)
	}
	s := poolStore(t)
	if res := balance(t, s); res.Admitted != 0 {
		t.Fatalf("the worker took an exam slot: %+v", res)
	}

	// One slot fewer: held 2 + 1 free is under 4.
	flag(t, "max_exam_machines", "1")
	if res := balance(t, s); res.Admitted != 1 {
		t.Fatalf("slot released: %+v", res)
	}
}

// The lab pool refill leaves the free exam slots alone, and an exam in use or in its pool is not counted twice.
func TestLabPoolRefillLeavesTheExamSlotsFree(t *testing.T) {
	hostedLabs(t, 4, 8)
	s := poolStore(t)
	flag(t, "max_exam_machines", "2")
	flag(t, "warm_pool_size", "9")
	if res := balance(t, s); res.Refilled != 2 {
		t.Fatalf("4 machines minus 2 exam slots: %+v", res)
	}

	asOwner(t, "DELETE FROM machines")
	learner := poolLearners(t, 1)[0]
	asOwner(t, "INSERT INTO machines (org_id, learner_id, kind, state, expires_at) SELECT org_id, id, 'exam', 'paused', now() + interval '3 hours' FROM learners WHERE id = '"+learner+"'")
	asOwner(t, "INSERT INTO machines (kind, state, runner_id, instance_id, ready_at, expires_at) VALUES ('exam', 'warm', gen_random_uuid(), 'inst-exam', now(), now() + interval '1 hour')")
	// held 2 (the exam in use and the exam pool row), free exam slots 0: two lab rows fit under 4.
	if res := balance(t, s); res.Refilled != 2 {
		t.Fatalf("exam in use and pool counted twice: %+v", res)
	}
	if n := count(t, "kind = 'lab' AND state = 'creating'"); n != "2" {
		t.Fatalf("lab pool rows: %s", n)
	}
}
