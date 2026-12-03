//go:build integration

package server_test

import (
	"context"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/google/uuid"

	"github.com/kibanyadev/dojo/internal/catalog"
	"github.com/kibanyadev/dojo/internal/cli"
	"github.com/kibanyadev/dojo/internal/server"
	"github.com/kibanyadev/dojo/internal/server/repo"
	"github.com/kibanyadev/dojo/internal/state"
)

// eventually polls cond until it holds or the deadline passes; what names the wait in the failure.
func eventually(t *testing.T, within time.Duration, what string, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(within); ; time.Sleep(250 * time.Millisecond) {
		if cond() {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("timed out after %s waiting for %s", within, what)
		}
	}
}

func rowField(t *testing.T, id, expr string) string {
	t.Helper()
	return strings.TrimSpace(asOwner(t, "SELECT "+expr+" FROM machines WHERE id = '"+id+"'"))
}

func runnerOf(t *testing.T, id string) string {
	return rowField(t, id, "coalesce(runner_id::text, '')")
}

func hasContainer(t *testing.T, runnerID string) bool {
	t.Helper()
	for _, n := range scopeObjects(t, "container") {
		if n == "dojo-m-"+runnerID {
			return true
		}
	}
	return false
}

// waitReady waits for the real worker to bring the row to ready and returns its runner id.
func waitReady(t *testing.T, id string) string {
	t.Helper()
	eventually(t, 120*time.Second, "lab "+id+" ready", func() bool {
		s := rowField(t, id, "state")
		if s == "failed" || s == "destroyed" {
			t.Fatalf("lab %s went %s: %s", id, s, machineRow(t, id))
		}
		return s == "ready"
	})
	r := runnerOf(t, id)
	if !hasContainer(t, r) {
		t.Fatalf("ready lab %s has no container dojo-m-%s: %v", id, r, scopeObjects(t, "container"))
	}
	return r
}

func waitDestroyed(t *testing.T, id, reason, runnerID string) {
	t.Helper()
	eventually(t, 90*time.Second, "lab "+id+" destroyed/"+reason, func() bool { return machineRow(t, id) == "destroyed/"+reason+"/true" })
	eventually(t, 30*time.Second, "container dojo-m-"+runnerID+" gone", func() bool { return !hasContainer(t, runnerID) })
}

func warmPool(t *testing.T) []string {
	t.Helper()
	return strings.Fields(asOwner(t, "SELECT id FROM machines WHERE kind = 'lab' AND learner_id IS NULL AND state = 'warm' AND runner_id IS NOT NULL"))
}

// The hosted lab, start to finish, on the real stack: the compose API's machine worker, pool step and timers, the
// real runner with its Docker backend, and the real CLI (design 3.11, R1-R22; build order row 25). Each stage
// builds on the one before, so a failure names the stage that broke.
func TestE2EHostedLabLifecycle(t *testing.T) {
	// Registered first so it runs last, after liveLabs's own cleanup: nothing of this test may outlive it.
	t.Cleanup(func() {
		for _, c := range scopeObjects(t, "container") {
			t.Errorf("container left behind: %s", c)
			_ = exec.Command("docker", "rm", "-f", c).Run()
		}
		for _, kind := range []string{"network", "volume"} {
			for _, n := range scopeObjects(t, kind) {
				t.Errorf("%s left behind: %s", kind, n)
				if id, ok := strings.CutPrefix(strings.TrimSuffix(n, "-state"), "dojo-m-"); ok {
					_ = curlRunner{t: t}.Destroy(context.Background(), id) // the runner removes a machine's network and volume by id
				}
			}
		}
	})

	us := labFixture(t, "ada", "bob", "cy")
	tree := fstest.MapFS{
		"support-l1/c/ticket.yaml": {Data: []byte("id: support-l1/c\ntitle: Fix the folder\nrole: support-l1\norder: 1\nest_minutes: 20\ntags: [permissions]\nbrief: b\nhints: [h]\n")},
		"support-l1/c/setup.sh":    {Data: []byte("#!/bin/sh\necho ran > /tmp/dojo-setup-ran\n")},
		"support-l1/c/check.sh":    {Data: []byte("#!/bin/sh\nexit 0\n")},
	}
	b, err := catalog.BuildBundle(tree, "support-l1/c")
	if err != nil {
		t.Fatal(err)
	}
	putBundle(t, b.Data)
	liveLabs(t)
	t.Cleanup(func() { flag(t, "max_concurrent_machines", "10") })
	const item = "support-l1/c"
	ada, bob, cy := us["ada"], us["bob"], us["cy"]

	// The CLI is ada's: her token and a key on disk, as a learner's laptop has them.
	t.Setenv("DOJO_HOME", filepath.Join(t.TempDir(), "home"))
	sshDir := t.TempDir()
	t.Setenv("DOJO_SSH_DIR", sshDir)
	if err := os.WriteFile(filepath.Join(sshDir, "id_ed25519"), []byte("private"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sshDir, "id_ed25519.pub"), []byte(newKey(t)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := state.SaveToken(ada.tok); err != nil {
		t.Fatal(err)
	}
	newApp := func(out *syncBuf) *cli.App {
		return &cli.App{
			Out: out, Now: time.Now,
			HTTP:  &http.Client{Timeout: 15 * time.Second, Transport: s3Redirect{api: ipTransport{newBrowser(t).ip}}},
			Login: cli.LoginConfig{APIURL: apiURL(t)},
		}
	}
	cliCtx, stopCLI := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(stopCLI)

	// Stage 1: a ceiling of one machine. Bob holds it; ada's `dojo start` queues behind him, tells
	// her so, and is admitted and reaches ready once bob's lab is destroyed.
	flag(t, "max_concurrent_machines", "1")
	code, m := bob.start(item, "")
	if code != 202 {
		t.Fatalf("bob start: %d %v", code, m)
	}
	bobLab := labOf(t, m)["id"].(string)
	bobRunner := waitReady(t, bobLab)

	startOut := &syncBuf{}
	startDone := make(chan error, 1)
	go func() { startDone <- newApp(startOut).Run(cliCtx, []string{"start", "--hosted", item}) }()
	eventually(t, 30*time.Second, "the CLI to say it is queued", func() bool {
		return strings.Contains(startOut.String(), "You are number 1 in line")
	})
	if n := strings.TrimSpace(asOwner(t, "SELECT count(*) FROM machines WHERE state = 'queued' AND learner_id IN (SELECT id FROM learners WHERE github_id = 1001)")); n != "1" {
		t.Fatalf("ada's queued rows: %s", n)
	}
	if n := count(t, "state IN ('preparing', 'ready', 'creating', 'warm')"); n != "1" {
		t.Fatalf("held machines at the ceiling: %s, want 1", n)
	}
	if code, out := bob.cancel(); code != 202 {
		t.Fatalf("bob cancel: %d %s", code, out)
	}
	waitDestroyed(t, bobLab, "canceled", bobRunner)
	select {
	case err := <-startDone:
		if err != nil {
			t.Fatalf("dojo start: %v\n%s", err, startOut.String())
		}
	case <-time.After(120 * time.Second):
		t.Fatalf("dojo start did not finish after the slot freed:\n%s", startOut.String())
	}
	if out := startOut.String(); !strings.Contains(out, "Your hosted machine is ready.") {
		t.Fatalf("dojo start output:\n%s", out)
	}
	adaLab := strings.TrimSpace(asOwner(t, "SELECT id FROM machines WHERE state = 'ready' AND learner_id IN (SELECT id FROM learners WHERE github_id = 1001)"))
	adaRunner := runnerOf(t, adaLab)
	if adaLab == "" || !hasContainer(t, adaRunner) {
		t.Fatalf("ada's lab %q has no container %q", adaLab, adaRunner)
	}

	// Stage 2 (R19): room for more and a pool of one. The pool fills with a real warm machine; cy's start
	// absorbs it (from_pool, the pool row ends absorbed), and the pool refills to its target.
	flag(t, "max_concurrent_machines", "3")
	flag(t, "warm_pool_size", "1")
	eventually(t, 120*time.Second, "the pool to fill", func() bool { return len(warmPool(t)) == 1 })
	warm1 := warmPool(t)[0]
	warm1Runner := runnerOf(t, warm1)
	if !hasContainer(t, warm1Runner) {
		t.Fatalf("the warm machine has no container dojo-m-%s", warm1Runner)
	}
	code, m = cy.start(item, "")
	if code != 202 || labOf(t, m)["from_pool"] != true {
		t.Fatalf("cy start: %d %v", code, m)
	}
	cyLab := labOf(t, m)["id"].(string)
	if got := runnerOf(t, cyLab); got != warm1Runner {
		t.Fatalf("cy's row runner %s, want the absorbed %s", got, warm1Runner)
	}
	if got := machineRow(t, warm1); got != "destroyed/absorbed/true" {
		t.Fatalf("pool row after absorption: %s", got)
	}
	waitReady(t, cyLab)
	eventually(t, 120*time.Second, "the pool to refill after the absorption", func() bool { return len(warmPool(t)) == 1 })
	warm2 := warmPool(t)[0]
	if warm2 == warm1 || !hasContainer(t, runnerOf(t, warm2)) {
		t.Fatalf("refilled pool row %s (was %s) has no fresh container", warm2, warm1)
	}

	// Stage 3: `dojo stop` ends ada's lab: the row reaches destroyed and the container goes.
	stopOut := &syncBuf{}
	if err := newApp(stopOut).Run(cliCtx, []string{"stop"}); err != nil || !strings.Contains(stopOut.String(), "Stopping your hosted machine.") {
		t.Fatalf("dojo stop: %v\n%s", err, stopOut.String())
	}
	waitDestroyed(t, adaLab, "canceled", adaRunner)
	if st, _ := state.Load(); st.HostedLab != nil {
		t.Errorf("hosted_lab kept after stop: %+v", st.HostedLab)
	}

	// Stage 4: cy's lab runs past its deadline; the timers stop it as expired and the worker destroys it.
	cyRunner := runnerOf(t, cyLab)
	asOwner(t, "UPDATE machines SET expires_at = now() - interval '1 minute' WHERE id = '"+cyLab+"'")
	waitDestroyed(t, cyLab, "expired", cyRunner)
	if n := stoppedEvents(t, "1003"); n != "1" {
		t.Errorf("cy's lab.stopped events: %s", n)
	}

	// Stage 5, setup for the reconciler and the reaper: bob starts again and takes the warm machine; the pool
	// refills once more, so two instances are alive and the reconciler's list is never empty.
	eventually(t, 60*time.Second, "one warm machine", func() bool { return len(warmPool(t)) == 1 })
	code, m = bob.start(item, "")
	if code != 202 {
		t.Fatalf("bob second start: %d %v", code, m)
	}
	lab2 := labOf(t, m)["id"].(string)
	lab2Runner := waitReady(t, lab2)
	eventually(t, 120*time.Second, "the pool to refill again", func() bool { return len(warmPool(t)) == 1 })
	warm3 := warmPool(t)[0]
	warm3Runner := runnerOf(t, warm3)
	if !hasContainer(t, warm3Runner) {
		t.Fatalf("warm machine %s has no container", warm3Runner)
	}

	// Stage 6 (R18, the runner's reaper): the runner re-applies every machine's memory limit every 10 s. Raise
	// one behind its back and it comes back. (The 3-hour age sweep of R7 cannot be waited for here; the
	// reaper unit test with an injected clock covers it.)
	mem := func() string {
		out, err := exec.Command("docker", "inspect", "--format", "{{.HostConfig.Memory}}", "dojo-m-"+lab2Runner).Output()
		if err != nil {
			t.Fatalf("inspect: %v", err)
		}
		return strings.TrimSpace(string(out))
	}
	const limit = "1073741824"
	if got := mem(); got != limit {
		t.Fatalf("machine memory limit %s, want %s", got, limit)
	}
	if out, err := exec.Command("docker", "update", "--memory", "2g", "--memory-swap", "2g", "dojo-m-"+lab2Runner).CombinedOutput(); err != nil {
		t.Fatalf("docker update: %v %s", err, out)
	}
	if got := mem(); got == limit {
		t.Fatal("the limit change did not take")
	}
	eventually(t, 40*time.Second, "the reaper to re-apply the memory limit", func() bool { return mem() == limit })
	if !hasContainer(t, lab2Runner) {
		t.Fatal("the reaper destroyed a young lab")
	}

	// Stage 7: the reconciler. A container gone behind the API's back is marked lost once its row has
	// been quiet for 2 minutes, as a lone loss while another instance is still listed; an instance that
	// vanished with nothing else listed is blamed on the runner, not the rows (mass-loss guard); an orphan
	// container is destroyed. The passes run here; the compose API's own reconciler waits its full
	// DOJO_RUNNER_RECONCILE_SECONDS (3600 in compose) before its first pass, so it cannot race these counts.
	store, err := repo.Open(context.Background(), apiDBURL(t)+"&application_name=it-e2e-reconcile")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	rn := curlRunner{t: t}
	rec := &server.Reconciler{Store: store, Runner: rn}
	rm := func(runnerID string) {
		if out, err := exec.Command("docker", "rm", "-f", "dojo-m-"+runnerID).CombinedOutput(); err != nil {
			t.Fatalf("docker rm: %v %s", err, out)
		}
	}
	age := func(id string) {
		asOwner(t, "UPDATE machines SET updated_at = now() - interval '3 minutes' WHERE id = '"+id+"'")
	}

	rm(lab2Runner)
	age(lab2)
	res, err := rec.Reconcile(context.Background())
	if err != nil || res.Skipped || res.Blocked || res.Lost != 1 {
		t.Fatalf("lone loss pass: %+v %v", res, err)
	}
	if got := rowField(t, lab2, "state || '/' || coalesce(end_reason, '')"); got != "failed/lost" {
		t.Fatalf("lost lab: %s", got)
	}
	if got := machineRow(t, warm3); !strings.HasPrefix(got, "warm/") {
		t.Fatalf("the pool row whose container is alive: %s", got)
	}

	rm(warm3Runner)
	age(warm3)
	res, err = rec.Reconcile(context.Background())
	if err != nil || !res.Blocked || res.Lost != 0 {
		t.Fatalf("guard pass: %+v %v", res, err)
	}
	if got := machineRow(t, warm3); !strings.HasPrefix(got, "warm/") {
		t.Fatalf("the guard let a row go: %s", got)
	}

	// The container is gone but its network and volume are not, and no row points at them any more (the lost row
	// let go of its runner id). The runner's destroy, called by id, takes them away; a leak here fails the test.
	// Until #312 makes the lost path free them itself, this call stands in for it.
	for _, id := range []string{lab2Runner, warm3Runner} {
		if err := rn.Destroy(context.Background(), id); err != nil {
			t.Fatalf("destroy leftovers of %s: %v", id, err)
		}
	}
	for _, kind := range []string{"network", "volume"} {
		if got := scopeObjects(t, kind); len(got) != 0 {
			t.Fatalf("leftover %ss after the runner's destroy: %v", kind, got)
		}
	}

	orphan := uuid.NewString()
	if _, err := rn.Create(context.Background(), orphan); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rn.Destroy(context.Background(), orphan) })
	if !hasContainer(t, orphan) {
		t.Fatalf("the orphan has no container")
	}
	res, err = rec.Reconcile(context.Background())
	if err != nil || res.Destroyed != 1 {
		t.Fatalf("orphan pass: %+v %v", res, err)
	}
	if hasContainer(t, orphan) || rn.listed(orphan) {
		t.Fatal("the orphan survived the reconciler")
	}
}
