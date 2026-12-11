//go:build integration

package server_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/kibanyadev/dojo/internal/catalog"
)

// quietMachines keeps the API's machine worker (it runs in the compose API at 1 s) away from rows that tests
// insert or move by hand: a trigger gives every row the worker would take a lease of a day. Only the live
// tests, which want the worker, drop it.
func quietMachines(t *testing.T) {
	t.Helper()
	// The pool step (PR 19) of the compose API (application_name dojo-api) must not rotate a warm row, admit a queued row or
	// refill the pool, open a session, stop a row as idle (the activity poll) or end an overdue row (the timers) under a test that moves rows by hand; it
	// fails in the database and its tick logs it.
	// Tests that exercise the step run it in the test process under another application name.
	asOwner(t, `CREATE OR REPLACE FUNCTION it_quiet_machines() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NEW.lease_until IS NULL AND NEW.state IN ('creating', 'preparing', 'stopping') THEN
    NEW.lease_until := now() + interval '1 day';
  END IF;
  IF current_setting('application_name') = 'dojo-api' AND (
       (TG_OP = 'UPDATE' AND OLD.state = 'queued' AND NEW.state = 'preparing') OR
       (TG_OP = 'UPDATE' AND OLD.state = 'warm' AND NEW.state = 'stopping' AND NEW.end_reason = 'rotated') OR
       (TG_OP = 'INSERT' AND NEW.state = 'creating' AND NEW.learner_id IS NULL) OR
       (TG_OP = 'UPDATE' AND OLD.state = 'ready' AND NEW.state = 'running') OR
       (TG_OP = 'UPDATE' AND NEW.state = 'stopping' AND NEW.end_reason IN ('idle', 'expired', 'start_failed'))) THEN
    RAISE EXCEPTION 'it_quiet_machines: the pool step is quiet in this test';
  END IF;
  RETURN NEW;
END $$`)
	// The API's machine worker must never take a lease either: a test that expires a lease by hand and leases
	// the row itself would race the worker's 1 s tick, and a row the worker takes gets a real container. The
	// check lives in its own trigger because a test that needs a freed (NULL) lease drops only the one above.
	asOwner(t, `CREATE OR REPLACE FUNCTION it_quiet_api() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF current_setting('application_name') = 'dojo-api' AND TG_OP = 'UPDATE'
     AND NEW.lease_until IS NOT NULL AND NEW.lease_until > clock_timestamp()
     AND (OLD.lease_until IS NULL OR OLD.lease_until <= clock_timestamp()) THEN
    RAISE EXCEPTION 'it_quiet_api: the machine worker takes no lease in this test';
  END IF;
  RETURN NEW;
END $$`)
	quietExam(t)
	asOwner(t, "DROP TRIGGER IF EXISTS it_quiet_machines ON machines")
	asOwner(t, "DROP TRIGGER IF EXISTS it_quiet_api ON machines")
	asOwner(t, "CREATE TRIGGER it_quiet_machines BEFORE INSERT OR UPDATE ON machines FOR EACH ROW EXECUTE FUNCTION it_quiet_machines()")
	asOwner(t, "CREATE TRIGGER it_quiet_api BEFORE UPDATE ON machines FOR EACH ROW EXECUTE FUNCTION it_quiet_api()")
	t.Cleanup(dropQuietMachines(t))
}

// dropQuietMachines drops both quiet triggers.
func dropQuietMachines(t *testing.T) func() {
	return func() {
		asOwner(t, "DROP TRIGGER IF EXISTS it_quiet_machines ON machines")
		asOwner(t, "DROP TRIGGER IF EXISTS it_quiet_api ON machines")
		asOwner(t, "DROP TRIGGER IF EXISTS it_quiet_exam ON exam_attempts")
	}
}

// liveLabs opens hosted labs for the real worker: no quiet trigger, the default ceilings, a clean table.
func liveLabs(t *testing.T) {
	t.Helper()
	dropQuietMachines(t)()
	// Rows an earlier test left holding an instance are destroyed by the worker first: deleting them would orphan
	// their containers into this test.
	endLiveMachines(t)
	asOwner(t, "DELETE FROM machines")
	// Pool size first: the live pool refill must never see the flag open with a pool of 1.
	asOwner(t, "UPDATE system_flags SET value = '0'::jsonb WHERE key = 'warm_pool_size'")
	asOwner(t, "UPDATE system_flags SET value = '0'::jsonb WHERE key = 'max_exam_machines'") // live lab tests keep every machine for labs (R51)
	asOwner(t, "UPDATE system_flags SET value = 'true'::jsonb WHERE key = 'hosted_labs_open'")
	t.Cleanup(func() {
		asOwner(t, "UPDATE system_flags SET value = '2'::jsonb WHERE key = 'max_exam_machines'")
		asOwner(t, "UPDATE system_flags SET value = 'false'::jsonb WHERE key = 'hosted_labs_open'")
		asOwner(t, "UPDATE system_flags SET value = '1'::jsonb WHERE key = 'warm_pool_size'")
		endLiveMachines(t)
		asOwner(t, "DELETE FROM machines")
	})
}

// endLiveMachines has the worker destroy every machine a live test left holding an instance, so a test that
// failed halfway never leaks a container into the next test or package (deleting the row would orphan it).
func endLiveMachines(t *testing.T) {
	t.Helper()
	asOwner(t, "UPDATE machines SET state = 'stopping', end_reason = 'stopped', lease_until = NULL "+
		"WHERE state IN ('creating', 'warm', 'preparing', 'ready', 'running') AND runner_id IS NOT NULL")
	for end := time.Now().Add(90 * time.Second); time.Now().Before(end); time.Sleep(300 * time.Millisecond) {
		if strings.TrimSpace(asOwner(t, "SELECT count(*) FROM machines WHERE state = 'stopping'")) == "0" {
			return
		}
	}
	t.Errorf("machines still stopping after 90 s: %s", asOwner(t, "SELECT id, state FROM machines WHERE state = 'stopping'"))
}

func scopeObjects(t *testing.T, kind string) []string {
	t.Helper()
	args := map[string][]string{
		"container": {"ps", "-a", "--format", "{{.Names}}"},
		"network":   {"network", "ls", "--format", "{{.Name}}"},
		"volume":    {"volume", "ls", "--format", "{{.Name}}"},
	}[kind]
	out, err := exec.Command("docker", append(args, "--filter", "label=dojo.scope="+composeProject(t))...).Output()
	if err != nil {
		t.Fatalf("docker %s: %v", kind, err)
	}
	return strings.Fields(string(out))
}

// machineIDOfObject returns the runner id in a machine object's name: dojo-m-<uuid>, with a volume's suffix after it.
func machineIDOfObject(name string) (string, bool) {
	id, ok := strings.CutPrefix(name, "dojo-m-")
	if !ok || len(id) < 36 {
		return "", false
	}
	return id[:36], true
}

func dockerExec(t *testing.T, name string, cmd ...string) string {
	t.Helper()
	out, err := exec.Command("docker", append([]string{"exec", name}, cmd...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("docker exec %s %v: %v %s", name, cmd, err, out)
	}
	return string(out)
}

// A hosted lab from POST /v1/labs to ready on the real runner, then DELETE to destroyed (design 3.11, PR 17).
func TestMachineWorkerStartToReadyToDestroyed(t *testing.T) {
	freshCatalog(t)
	seedCatalog(t)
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
	asOwner(t, "DELETE FROM events")
	t.Cleanup(func() { asOwner(t, "DELETE FROM events") })
	resetLearners(t, "1001", "1002")
	signUp(t, "ada")
	signUp(t, "bob")
	c := newCLIClient(t)
	ada := labUser{c, cliToken(t, c, "ada")}
	liveLabs(t)
	adaS, bobS := openMachineStream(t, "ada"), openMachineStream(t, "bob")

	key := newKey(t)
	code, m := ada.start("support-l1/c", key)
	if code != 202 {
		t.Fatalf("start: %d %v", code, m)
	}
	id := labOf(t, m)["id"].(string)

	// The steps only move forward and reach ready.
	order := []string{"preparing/", "preparing/machine", "preparing/boot", "preparing/setup", "ready/key"}
	last, seen := -1, map[string]bool{}
	deadline := time.Now().Add(180 * time.Second)
	for last != len(order)-1 {
		if time.Now().After(deadline) {
			t.Fatalf("not ready in time, last seen %v; row: %s", seen, asOwner(t, "SELECT state, step, lease_until FROM machines WHERE id = '"+id+"'"))
		}
		cur := strings.TrimSpace(asOwner(t, "SELECT state || '/' || coalesce(step, '') FROM machines WHERE id = '"+id+"'"))
		idx := -1
		for i, o := range order {
			if o == cur {
				idx = i
			}
		}
		if idx < last || idx < 0 {
			t.Fatalf("step went %q after %q", cur, order[max(last, 0)])
		}
		last, seen[cur] = idx, true
		time.Sleep(100 * time.Millisecond)
	}
	// The boot step lasts one setup exec, shorter than a poll through psql, so the stream below is what proves
	// every step ran: it carries one event per step change.
	row := strings.TrimSpace(asOwner(t, "SELECT key_authorized || '/' || (expires_at - ready_at) || '/' || runner_id FROM machines WHERE id = '"+id+"'"))
	parts := strings.Split(row, "/")
	if len(parts) != 3 || parts[0] != "true" || parts[1] != "01:30:00" {
		t.Fatalf("ready row: %q", row)
	}
	name := "dojo-m-" + parts[2]
	if got := scopeObjects(t, "container"); len(got) != 1 || got[0] != name {
		t.Fatalf("machine containers: %v, want [%s]", got, name)
	}
	if got := dockerExec(t, name, "cat", "/tmp/dojo-setup-ran"); strings.TrimSpace(got) != "ran" {
		t.Fatalf("setup.sh did not run: %q", got)
	}
	if got := dockerExec(t, name, "cat", "/usr/local/lib/dojo/learner.pub"); !strings.HasPrefix(got, strings.Fields(key)[0]+" "+strings.Fields(key)[1]) {
		t.Fatalf("learner.pub: %q", got)
	}
	if n := strings.TrimSpace(asOwner(t, "SELECT count(*) FROM events e JOIN learners l ON l.id = e.learner_id WHERE l.github_id = 1001 AND e.type = 'lab.started' AND e.payload->>'item_id' = 'support-l1/c'")); n != "1" {
		t.Fatalf("lab.started events: %s", n)
	}

	// DELETE goes to stopping, then the worker destroys the machine.
	if code, out := ada.cancel(); code != 202 {
		t.Fatalf("cancel: %d %s", code, out)
	}
	for end := time.Now().Add(90 * time.Second); machineRow(t, id) != "destroyed/canceled/true"; {
		if time.Now().After(end) {
			t.Fatalf("not destroyed: %s", machineRow(t, id))
		}
		time.Sleep(200 * time.Millisecond)
	}
	if n := stoppedEvents(t, "1001"); n != "1" {
		t.Fatalf("lab.stopped events: %s", n)
	}
	for _, kind := range []string{"container", "network", "volume"} {
		if got := scopeObjects(t, kind); len(got) != 0 {
			t.Fatalf("leftover %ss: %v", kind, got)
		}
	}
	if left := strings.TrimSpace(asOwner(t, "SELECT coalesce(runner_id::text, '') || coalesce(instance_id, '') || coalesce(host(private_ip), '') FROM machines WHERE id = '"+id+"'")); left != "" {
		t.Fatalf("ids left on the ended row: %q", left)
	}

	// The owner sees every change in order, nobody else sees any.
	var want []string
	for _, s := range []string{"preparing", "preparing", "preparing", "preparing", "ready", "stopping", "destroyed"} {
		want = append(want, fmt.Sprintf(`{"id":"%s","state":"%s"}`, id, s))
	}
	// The stream says ended for a destroyed row (the learner's view).
	want[len(want)-1] = fmt.Sprintf(`{"id":"%s","state":"ended"}`, id)
	got := machineEvents(adaS, time.Second)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("ada machine events:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if got := machineEvents(bobS, 500*time.Millisecond); len(got) != 0 {
		t.Fatalf("bob got ada's events: %v", got)
	}
	var ev struct{ Lab map[string]any }
	_, out := ada.c.call("GET", "/v1/labs/current", ada.tok, nil)
	if err := json.Unmarshal([]byte(out), &ev); err != nil || ev.Lab["state"] != "ended" || !bytes.Contains([]byte(out), []byte(`"end_reason":"canceled"`)) {
		t.Fatalf("current after destroy: %s", out)
	}
}

// quietExam keeps the exam sweeper and the scoring worker of the compose API (every transaction of either sets
// dojo.actor) from moving an attempt a test seeds by hand: clock start, resume, access, deadline submit, defend close,
// publication, the lost move and the scoring lease all write exam_attempts.
func quietExam(t *testing.T) {
	t.Helper()
	asOwner(t, `CREATE OR REPLACE FUNCTION it_quiet_exam() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF current_setting('application_name') = 'dojo-api' AND current_setting('dojo.actor', true) IN ('exam_sweeper', 'exam_scorer') THEN
    RAISE EXCEPTION 'it_quiet_exam: the exam sweeper and the scoring worker are quiet in this test';
  END IF;
  RETURN NEW;
END $$`)
	asOwner(t, "DROP TRIGGER IF EXISTS it_quiet_exam ON exam_attempts")
	asOwner(t, "CREATE TRIGGER it_quiet_exam BEFORE UPDATE ON exam_attempts FOR EACH ROW EXECUTE FUNCTION it_quiet_exam()")
	t.Cleanup(func() { asOwner(t, "DROP TRIGGER IF EXISTS it_quiet_exam ON exam_attempts") })
}
