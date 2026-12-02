//go:build integration

package server_test

import (
	"context"
	"os/exec"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kibanyadev/dojo/internal/catalog"
	"github.com/kibanyadev/dojo/internal/server/repo"
)

func machineUUID(t *testing.T, s string) pgtype.UUID {
	t.Helper()
	u, err := uuid.Parse(strings.TrimSpace(s))
	if err != nil {
		t.Fatal(err)
	}
	return pgtype.UUID{Bytes: u, Valid: true}
}

// The failure writes of PR 18 against the real schema: the lease says whether it was reclaimed, a restart takes a
// fresh runner id and clears the old instance, and every write is guarded by what the worker read.
func TestMachineFailureWrites(t *testing.T) {
	ctx := context.Background()
	freshCatalog(t)
	seedCatalog(t)
	l := machinesLearner(t)
	// This test only moves rows through its own store; nothing here may start a container. If one exists the
	// API's worker got a row, so fail here, not in a later test, and remove it.
	t.Cleanup(func() {
		if got := scopeObjects(t, "container"); len(got) != 0 {
			t.Errorf("containers left by the machine failure writes: %v", got)
			if out, err := exec.Command("docker", append([]string{"rm", "-f"}, got...)...).CombinedOutput(); err != nil {
				t.Errorf("docker rm: %v %s", err, out)
			}
		}
	})
	store, err := repo.Open(ctx, apiDBURL(t))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	// Leases expired a second ago would let the API's own worker race the test: the it_quiet_api trigger makes
	// the database refuse any lease the API takes, so the test claims the rows itself.
	insert := func(cols, vals string) string {
		return strings.Fields(asOwner(t, machineSQL(l, "kind, item_id, "+cols, "'lab', 'support-l1/c', "+vals)+" RETURNING id"))[0]
	}
	lease := func(id string) repo.MachineLease {
		t.Helper()
		asOwner(t, "UPDATE machines SET lease_until = now() - interval '1 second' WHERE id = '"+id+"'")
		got, err := store.LeaseMachines(ctx, 10)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range got {
			if uuid.UUID(m.ID.Bytes).String() == id {
				return m
			}
		}
		t.Fatalf("row %s not leased", id)
		return repo.MachineLease{}
	}
	row := func(id, cols string) string {
		return strings.TrimSpace(asOwner(t, "SELECT "+cols+" FROM machines WHERE id = '"+id+"'"))
	}

	// Reclaimed and the new columns come through the lease.
	id := insert("state, step, runner_id, instance_id, private_ip, tries, failure_detail",
		"'preparing', 'boot', gen_random_uuid(), 'inst-1', '10.213.0.2', 1, 'timeout'")
	got := lease(id)
	if !got.Reclaimed || got.Tries != 1 || got.Detail != "timeout" {
		t.Fatalf("lease %+v", got)
	}
	// A row freed by a worker (lease null) is not reclaimed.
	asOwner(t, "DROP TRIGGER IF EXISTS it_quiet_machines ON machines")
	asOwner(t, "UPDATE machines SET lease_until = NULL WHERE id = '"+id+"'")
	got2, err := store.LeaseMachines(ctx, 10)
	quietMachines(t)
	if err != nil || len(got2) != 1 || got2[0].Reclaimed {
		t.Fatalf("fresh lease %+v %v", got2, err)
	}

	// Restart: fresh runner id, tries plus one, ids cleared, step machine, still preparing, detail cleared.
	asOwner(t, "UPDATE machines SET tries = 0 WHERE id = '"+id+"'")
	cur := lease(id)
	oldRunner := row(id, "runner_id")
	if ok, err := store.RestartMachine(ctx, cur, 30*time.Second); err != nil || !ok {
		t.Fatalf("restart: %v %v", ok, err)
	}
	if r := row(id, "state||'/'||step||'/'||tries||'/'||(runner_id <> '"+oldRunner+"')||'/'||(instance_id IS NULL)||'/'||(private_ip IS NULL)||'/'||from_pool||'/'||(failure_detail IS NULL)||'/'||(lease_until > now())"); r != "preparing/machine/1/true/true/true/false/true/true" {
		t.Fatalf("restarted row: %s", r)
	}
	// The same lease again is refused: the runner id moved.
	if ok, _ := store.RestartMachine(ctx, cur, time.Second); ok {
		t.Fatal("a stale restart landed")
	}
	// No tries left: the database refuses a third machine.
	cur = lease(id)
	if ok, _ := store.RestartMachine(ctx, cur, time.Second); ok {
		t.Fatal("restart past the tries ceiling landed")
	}
	if got := row(id, "tries"); got != "1" {
		t.Fatalf("tries %s", got)
	}

	// The quiet trigger turns the freed lease into a day-long one, so lease_until is not asserted here.
	// Mark keeps the lease and the state; Fail moves to stopping with the reason and detail, once.
	cur = lease(id)
	if ok, err := store.MarkMachineFailure(ctx, cur, "backend_error"); err != nil || !ok || row(id, "failure_detail||'/'||state") != "backend_error/preparing" {
		t.Fatalf("mark: %v %v %s", ok, err, row(id, "failure_detail"))
	}
	if ok, err := store.FailMachine(ctx, cur, "start_failed", "backend_error"); err != nil || !ok {
		t.Fatalf("fail: %v %v", ok, err)
	}
	if r := row(id, "state||'/'||end_reason||'/'||failure_detail||'/'||(runner_id IS NOT NULL)"); r != "stopping/start_failed/backend_error/true" {
		t.Fatalf("failed row: %s", r)
	}
	if ok, _ := store.FailMachine(ctx, cur, "setup", "again"); ok {
		t.Fatal("a second fail landed on a stopping row")
	}
	// The final state arrives only through EndMachine, after the destroy, and reports reason and detail.
	end, err := store.EndMachine(ctx, lease(id))
	if err != nil || !end.Ended || end.State != "failed" || end.EndReason != "start_failed" || end.Detail != "backend_error" {
		t.Fatalf("end %+v %v", end, err)
	}
	if r := row(id, "state||'/'||(runner_id IS NULL)||'/'||(ended_at IS NOT NULL)"); r != "failed/true/true" {
		t.Fatalf("ended row: %s", r)
	}
	// lab.failed lands with its reason and detail.
	if err := store.RecordLabFailed(ctx, machineUUID(t, l), "support-l1/c", "setup", "setup.sh exited with code 3"); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(asOwner(t, "SELECT payload->>'reason' || '/' || (payload->>'detail') FROM events WHERE learner_id = '"+l+"' AND type = 'lab.failed'")); got != "setup/setup.sh exited with code 3" {
		t.Fatalf("event payload %q", got)
	}
}

// A ticket whose setup.sh exits 3 ends failed with end_reason setup, the output tail kept for the operator and
// lab.failed written once, with no machine left behind (design 3.11, PR 18).
func TestMachineWorkerSetupFailure(t *testing.T) {
	freshCatalog(t)
	seedCatalog(t)
	tree := fstest.MapFS{
		"support-l1/c/ticket.yaml": {Data: []byte("id: support-l1/c\ntitle: Fix the folder\nrole: support-l1\norder: 1\nest_minutes: 20\ntags: [permissions]\nbrief: b\nhints: [h]\n")},
		"support-l1/c/setup.sh":    {Data: []byte("#!/bin/sh\necho breaking-it-badly\nexit 3\n")},
		"support-l1/c/check.sh":    {Data: []byte("#!/bin/sh\nexit 0\n")},
	}
	b, err := catalog.BuildBundle(tree, "support-l1/c")
	if err != nil {
		t.Fatal(err)
	}
	putBundle(t, b.Data)
	asOwner(t, "DELETE FROM events")
	t.Cleanup(func() { asOwner(t, "DELETE FROM events") })
	resetLearners(t, "1001")
	signUp(t, "ada")
	c := newCLIClient(t)
	ada := labUser{c, cliToken(t, c, "ada")}
	liveLabs(t)

	code, m := ada.start("support-l1/c", "")
	if code != 202 {
		t.Fatalf("start: %d %v", code, m)
	}
	id := labOf(t, m)["id"].(string)
	for end := time.Now().Add(180 * time.Second); machineRow(t, id) != "failed/setup/true"; {
		if time.Now().After(end) {
			t.Fatalf("not failed: %s", asOwner(t, "SELECT state, step, end_reason, tries, lease_until FROM machines WHERE id = '"+id+"'"))
		}
		time.Sleep(200 * time.Millisecond)
	}
	row := strings.TrimSpace(asOwner(t, "SELECT tries || '/' || (runner_id IS NULL) || '/' || (instance_id IS NULL) || '/' || failure_detail FROM machines WHERE id = '"+id+"'"))
	if want := "0/true/true/setup.sh exited with code 3\nbreaking-it-badly"; row != want {
		t.Fatalf("row %q, want %q", row, want)
	}
	if n := strings.TrimSpace(asOwner(t, "SELECT count(*) FROM events e JOIN learners l ON l.id = e.learner_id WHERE l.github_id = 1001 AND e.type = 'lab.failed' AND e.payload->>'reason' = 'setup' AND e.payload->>'detail' = 'setup.sh exited with code 3'")); n != "1" {
		t.Fatalf("lab.failed events: %s", n)
	}
	if n := stoppedEvents(t, "1001"); n != "0" {
		t.Fatalf("lab.stopped for a failed lab: %s", n)
	}
	for _, kind := range []string{"container", "network", "volume"} {
		if got := scopeObjects(t, kind); len(got) != 0 {
			t.Fatalf("leftover %ss: %v", kind, got)
		}
	}
	if ok := strings.TrimSpace(asOwner(t, "SELECT ticket_progress.lab_state FROM ticket_progress JOIN learners l ON l.id = learner_id WHERE l.github_id = 1001 AND item_id = 'support-l1/c'")); ok != "failed" {
		t.Fatalf("lab_state %q", ok)
	}
}

// The quiet triggers keep the compose API's machine worker (1 s tick) off every row a test leases by hand, even
// a row whose lease expired: the worker would otherwise take it within a tick and, on a boot or machine step,
// start a real container for it.
func TestQuietMachinesKeepTheAPIWorkerOffExpiredLeases(t *testing.T) {
	l := machinesLearner(t)
	id := strings.Fields(asOwner(t, machineSQL(l, "kind, item_id, state, step, runner_id, tries",
		"'lab', 'support-l1/c', 'preparing', 'machine', gen_random_uuid(), 0")+" RETURNING id"))[0]
	asOwner(t, "UPDATE machines SET lease_until = now() - interval '1 second' WHERE id = '"+id+"'")
	time.Sleep(4 * time.Second)
	if got := strings.TrimSpace(asOwner(t, "SELECT (lease_until < now()) || '/' || state || '/' || step FROM machines WHERE id = '"+id+"'")); got != "true/preparing/machine" {
		t.Fatalf("the API worker took the row: %s", got)
	}
	if got := scopeObjects(t, "container"); len(got) != 0 {
		t.Fatalf("containers: %v", got)
	}
}
