//go:build integration

package server_test

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kibanyadev/dojo/internal/runnerapi"
	"github.com/kibanyadev/dojo/internal/server"
	"github.com/kibanyadev/dojo/internal/server/repo"
)

// The teardown worker and the orphan sweep (design 3.14, PR 9, R82) against the real database. The worker runs in the
// test process under its own application name; the quiet trigger keeps the compose API's worker off the rows.

type diskRunner struct {
	mu      sync.Mutex
	deleted []string
	errs    map[string]error
	listed  []runnerapi.Disk
	pause   time.Duration
}

func (r *diskRunner) DeleteDisk(_ context.Context, id string) error {
	time.Sleep(r.pause)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.deleted = append(r.deleted, id)
	return r.errs[id]
}

func (r *diskRunner) ListDisks(context.Context) ([]runnerapi.Disk, error) { return r.listed, nil }

func (r *diskRunner) sorted() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	d := append([]string(nil), r.deleted...)
	sort.Strings(d)
	return strings.Join(d, ",")
}

func teardownWorker(t *testing.T, rn server.DiskRunner) *server.TeardownWorker {
	t.Helper()
	store, err := repo.Open(context.Background(), apiDBURL(t)+"&application_name=pr9-teardown")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	return &server.TeardownWorker{Store: store.Queries(), Runner: rn}
}

// quietTeardown fails the compose API's lease and adoption in the database for the length of the test, and clears the
// rows the test made.
func quietTeardown(t *testing.T) {
	t.Helper()
	asOwner(t, `CREATE OR REPLACE FUNCTION it_quiet_teardown() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF current_setting('application_name') = 'dojo-api' THEN
    RAISE EXCEPTION 'it_quiet_teardown: the teardown worker is quiet in this test';
  END IF;
  RETURN NEW;
END $$`)
	asOwner(t, "DROP TRIGGER IF EXISTS it_quiet_teardown ON teardown_jobs")
	asOwner(t, "CREATE TRIGGER it_quiet_teardown BEFORE INSERT OR UPDATE ON teardown_jobs FOR EACH ROW EXECUTE FUNCTION it_quiet_teardown()")
	clean := func() { asOwner(t, "DELETE FROM teardown_jobs WHERE resource_id LIKE 'td-%'") }
	clean()
	t.Cleanup(func() {
		clean()
		asOwner(t, "DROP TRIGGER IF EXISTS it_quiet_teardown ON teardown_jobs")
	})
}

func tdRow(t *testing.T, resource, attempt, extra string) {
	t.Helper()
	a := "NULL"
	if attempt != "" {
		a = "'" + attempt + "'"
	}
	asOwner(t, "INSERT INTO teardown_jobs (kind, resource_id, attempt_id) VALUES ('disk', '"+resource+"', "+a+")")
	if extra != "" {
		asOwner(t, "UPDATE teardown_jobs SET "+extra+" WHERE resource_id = '"+resource+"'")
	}
}

func tdPublished(t *testing.T, l, age string) string {
	t.Helper()
	return egAttempt(t, l, "state, started_at, deadline, submitted_at, defend_closed_at, result, items_passed, published_at, grade_status, "+snapCols,
		"'published', now(), now() + interval '1 hour', now(), now(), 'not_yet', 1, now() - interval '"+age+"', 'published', "+snap)
}

func tdState(t *testing.T, resource string) string {
	t.Helper()
	return dbq(t, "SELECT (done_at IS NOT NULL)||'|'||tries||'|'||(next_at IS NULL)||'|'||coalesce(last_error, '') FROM teardown_jobs WHERE resource_id = '"+resource+"'")
}

func TestTeardownWorkerDeletesOnlyDueRows(t *testing.T) {
	l := guardsFixture(t)
	quietTeardown(t)
	egReset(t, l)
	old := tdPublished(t, l, "7 days 2 hours")
	fresh := tdPublished(t, l, "1 hour")
	grace := tdPublished(t, l, "7 days 30 minutes")
	appealed := tdPublished(t, l, "1 hour")
	asOwner(t, eaNoTrigger+"INSERT INTO exam_appeals (org_id, attempt_id, reason) SELECT org_id, id, 'late' FROM exam_attempts WHERE id = '"+appealed+"'"+eaTrigger)
	asOwner(t, "UPDATE exam_attempts SET published_at = now() - interval '9 days' WHERE id = '"+appealed+"'")
	voided := egAttempt(t, l, egRun, egRunV)
	asOwner(t, "UPDATE exam_attempts SET state = 'voided', voided_at = now() WHERE id = '"+voided+"'")
	lost := egAttempt(t, l, egLost, egLostV)
	submitted := egAttempt(t, l, egSub, egSubV)

	tdRow(t, "td-old", old, "")
	tdRow(t, "td-fresh", fresh, "")
	tdRow(t, "td-grace", grace, "")
	tdRow(t, "td-appeal", appealed, "")
	tdRow(t, "td-voided", voided, "")
	tdRow(t, "td-lost", lost, "")
	tdRow(t, "td-submitted", submitted, "")
	tdRow(t, "td-gone", "", "")
	tdRow(t, "td-later", "", "next_at = now() + interval '10 minutes'")
	tdRow(t, "td-done", "", "done_at = now()")

	rn := &diskRunner{}
	n, err := teardownWorker(t, rn).Tick(context.Background())
	if err != nil || n != 4 {
		t.Fatalf("tick: %d %v", n, err)
	}
	if got := rn.sorted(); got != "td-gone,td-lost,td-old,td-voided" {
		t.Fatalf("deleted %s", got)
	}
	for _, r := range []string{"td-old", "td-voided", "td-lost", "td-gone"} {
		if got := tdState(t, r); got != "true|0|true|" {
			t.Errorf("%s: %s", r, got)
		}
	}
	for _, r := range []string{"td-fresh", "td-grace", "td-appeal", "td-submitted"} {
		if got := tdState(t, r); got != "false|0|true|" {
			t.Errorf("%s changed: %s", r, got)
		}
	}
	if n, err := teardownWorker(t, rn).Tick(context.Background()); err != nil || n != 0 {
		t.Fatalf("second tick: %d %v", n, err)
	}
	if got := dbq(t, "SELECT count(*) FROM exam_attempts WHERE learner_id = '"+l+"' AND state IN ('published', 'voided', 'lost', 'submitted')"); got != "7" {
		t.Fatalf("the worker moved an attempt: %s", got)
	}
}

func TestTeardownWorkerRunnerAnswers(t *testing.T) {
	quietTeardown(t)
	tdRow(t, "td-404", "", "")
	tdRow(t, "td-busy", "", "")
	tdRow(t, "td-down", "", "")
	rn := &diskRunner{errs: map[string]error{"td-404": runnerapi.ErrNotFound, "td-busy": runnerapi.ErrInUse, "td-down": errors.New("runner POST: connection refused")}}
	w := teardownWorker(t, rn)
	if n, err := w.Tick(context.Background()); err != nil || n != 1 {
		t.Fatalf("tick: %d %v", n, err)
	}
	if got := tdState(t, "td-404"); got != "true|0|true|" {
		t.Fatalf("404: %s", got)
	}
	if got := tdState(t, "td-busy"); got != "false|1|false|the disk's machine still exists" {
		t.Fatalf("in use: %s", got)
	}
	if got := tdState(t, "td-down"); got != "false|1|false|runner POST: connection refused" {
		t.Fatalf("down: %s", got)
	}
	if got := dbq(t, "SELECT round(extract(epoch FROM next_at - now() ) / 10)::int FROM teardown_jobs WHERE resource_id = 'td-busy'"); got != "6" {
		t.Fatalf("first backoff: %s", got)
	}
	// Not due again until next_at passes; then the wait grows, and a done runner answer ends it.
	if n, err := w.Tick(context.Background()); err != nil || n != 0 || len(rn.deleted) != 3 {
		t.Fatalf("early tick: %d %v %v", n, err, rn.deleted)
	}
	asOwner(t, "UPDATE teardown_jobs SET next_at = now() - interval '1 second' WHERE resource_id = 'td-busy'")
	if n, err := w.Tick(context.Background()); err != nil || n != 0 {
		t.Fatalf("retry tick: %d %v", n, err)
	}
	if got := dbq(t, "SELECT tries||'|'||round(extract(epoch FROM next_at - now()) / 10)::int FROM teardown_jobs WHERE resource_id = 'td-busy'"); got != "2|30" {
		t.Fatalf("second backoff: %s", got)
	}
	asOwner(t, "UPDATE teardown_jobs SET tries = 9, next_at = now() - interval '1 second' WHERE resource_id = 'td-busy'")
	rn.mu.Lock()
	delete(rn.errs, "td-busy")
	rn.mu.Unlock()
	if n, err := w.Tick(context.Background()); err != nil || n != 1 {
		t.Fatalf("recovery tick: %d %v", n, err)
	}
	if got := tdState(t, "td-busy"); got != "true|9|true|" {
		t.Fatalf("recovered: %s", got)
	}
}

func TestTeardownWorkersNeverDeleteARowTwice(t *testing.T) {
	quietTeardown(t)
	const rows = 40
	for i := range rows {
		tdRow(t, fmt.Sprintf("td-c%02d", i), "", "")
	}
	rn := &diskRunner{pause: 5 * time.Millisecond}
	var wg sync.WaitGroup
	for range 4 {
		w := teardownWorker(t, rn)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				n, err := w.Tick(context.Background())
				if err != nil {
					t.Error(err)
					return
				}
				if n == 0 {
					return
				}
			}
		}()
	}
	wg.Wait()
	seen := map[string]int{}
	for _, d := range rn.deleted {
		seen[d]++
	}
	if len(seen) != rows || len(rn.deleted) != rows {
		t.Fatalf("%d deletions of %d disks, want %d once each", len(rn.deleted), len(seen), rows)
	}
	if got := dbq(t, "SELECT count(*) FROM teardown_jobs WHERE resource_id LIKE 'td-c%' AND done_at IS NULL"); got != "0" {
		t.Fatalf("%s rows left open", got)
	}
}

func TestTeardownOrphanSweep(t *testing.T) {
	l := guardsFixture(t)
	quietTeardown(t)
	egReset(t, l)
	sub := egAttempt(t, l, egSub, egSubV)
	tdRow(t, "td-owned", sub, "")
	tdRow(t, "td-redone", "", "done_at = now() - interval '2 days', tries = 3, last_error = 'x'")
	tdRow(t, "td-busy-row", "", "next_at = now() + interval '10 minutes', tries = 2")
	rn := &diskRunner{listed: []runnerapi.Disk{
		{ID: "td-owned", DetachedAt: time.Now().Add(-3 * time.Hour)},
		{ID: "td-redone", DetachedAt: time.Now().Add(-3 * time.Hour)},
		{ID: "td-busy-row", DetachedAt: time.Now().Add(-3 * time.Hour)},
		{ID: "td-orphan", DetachedAt: time.Now().Add(-2 * time.Hour)},
		{ID: "td-young", DetachedAt: time.Now().Add(-10 * time.Minute)},
	}}
	w := teardownWorker(t, rn)
	if err := w.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := dbq(t, "SELECT string_agg(resource_id, ',' ORDER BY resource_id) FROM teardown_jobs WHERE resource_id LIKE 'td-%'"); got != "td-busy-row,td-orphan,td-owned,td-redone" {
		t.Fatalf("rows: %s", got)
	}
	if got := dbq(t, "SELECT (attempt_id IS NULL)||'|'||(done_at IS NULL)||'|'||tries FROM teardown_jobs WHERE resource_id = 'td-orphan'"); got != "true|true|0" {
		t.Fatalf("orphan row: %s", got)
	}
	if got := tdState(t, "td-redone"); got != "false|0|true|" {
		t.Fatalf("reopened row: %s", got)
	}
	if got := tdState(t, "td-owned"); got != "false|0|true|" {
		t.Fatalf("owned row touched: %s", got)
	}
	if got := dbq(t, "SELECT tries FROM teardown_jobs WHERE resource_id = 'td-busy-row'"); got != "2" {
		t.Fatalf("open row touched: %s", got)
	}
	// The sweep makes the orphan due; the worker then deletes it and the reopened disk, never the owned one.
	if n, err := w.Tick(context.Background()); err != nil || n != 2 {
		t.Fatalf("tick: %d %v", n, err)
	}
	if got := rn.sorted(); got != "td-orphan,td-redone" {
		t.Fatalf("deleted %s", got)
	}
	// A second sweep finds the done rows' disks still listed (the runner has not removed them): both reopen, idempotently.
	if err := w.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := dbq(t, "SELECT count(*) FROM teardown_jobs WHERE resource_id LIKE 'td-%'"); got != "4" {
		t.Fatalf("rows after a second sweep: %s", got)
	}
}
