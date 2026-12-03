//go:build integration

package server_test

import (
	"strings"
	"testing"
)

const machinesGH = "9032"

// machinesLearner inserts one learner for machine rows and removes it (and so its machines) at the end.
func machinesLearner(t *testing.T) string {
	t.Helper()
	quietMachines(t)
	clean := func() {
		asOwner(t, "DELETE FROM machines")
		asOwner(t, "DELETE FROM learners WHERE github_id = "+machinesGH)
	}
	clean()
	t.Cleanup(clean)
	id := asOwner(t, "INSERT INTO learners (org_id, github_id, github_login, username, age_confirmed_at, terms_accepted_at, terms_version) "+
		"SELECT id, "+machinesGH+", 'machines-it', 'machines-it', now(), now(), '2026-11-20' FROM orgs WHERE slug = 'public' RETURNING id")
	return strings.Fields(id)[0]
}

func machineSQL(l, cols, vals string) string {
	return "INSERT INTO machines (org_id, learner_id, " + cols + ") SELECT org_id, id, " + vals + " FROM learners WHERE id = '" + l + "'"
}

func TestMachinesFlagsSeeded(t *testing.T) {
	got := asOwner(t, "SELECT string_agg(key || '=' || value::text, ',' ORDER BY key) FROM system_flags WHERE key IN "+
		"('hosted_labs_open','max_concurrent_machines','max_free_lab_machines','warm_pool_size')")
	if want := "hosted_labs_open=false,max_concurrent_machines=10,max_free_lab_machines=8,warm_pool_size=1"; got != want {
		t.Fatalf("flags: %q, want %q", got, want)
	}
}

func TestMachinesChecks(t *testing.T) {
	l := machinesLearner(t)
	asOwner(t, machineSQL(l, "kind, item_id, state, step", "'lab', 'a/b', 'ready', 'key'"))
	asOwner(t, "DELETE FROM machines")
	asOwner(t, "INSERT INTO machines (kind, state, expires_at) VALUES ('lab', 'warm', now())")

	rejects(t, "bad kind", machineSQL(l, "kind, item_id, state", "'vm', 'a/b', 'ready'"), "machines_kind_check")
	rejects(t, "bad state", machineSQL(l, "kind, item_id, state", "'lab', 'a/b', 'booting'"), "machines_state_check")
	rejects(t, "bad step", machineSQL(l, "kind, item_id, state, step", "'lab', 'a/b', 'ready', 'done'"), "machines_step_check")
	rejects(t, "bad end_reason", machineSQL(l, "kind, item_id, state, end_reason", "'lab', 'a/b', 'stopping', 'gone'"), "machines_end_reason_check")
	for _, r := range []string{"idle", "quota"} {
		asOwner(t, machineSQL(l, "kind, item_id, state, end_reason, ended_at", "'lab', 'a/b', 'destroyed', '"+r+"', now()"))
		asOwner(t, "DELETE FROM machines")
		rejects(t, r+" cannot end failed", machineSQL(l, "kind, item_id, state, end_reason, ended_at", "'lab', 'a/b', 'failed', '"+r+"', now()"), "machines_failed_reason")
	}
	asOwner(t, machineSQL(l, "kind, item_id, state, last_activity_at, quota_ends_at", "'lab', 'a/b', 'running', now(), now()"))
	asOwner(t, "DELETE FROM machines")
	rejects(t, "item_id too short", machineSQL(l, "kind, item_id, state", "'lab', 'ab', 'ready'"), "machines_item_id_check")
	rejects(t, "item_id too long", machineSQL(l, "kind, item_id, state", "'lab', '"+strings.Repeat("a", 65)+"', 'ready'"), "machines_item_id_check")
	rejects(t, "tries 3", machineSQL(l, "kind, item_id, state, tries", "'lab', 'a/b', 'ready', 3"), "machines_tries_check")
	rejects(t, "failure_detail over 16384", machineSQL(l, "kind, item_id, state, end_reason, ended_at, failure_detail",
		"'lab', 'a/b', 'failed', 'setup', now(), '"+strings.Repeat("x", 16385)+"'"), "machines_failure_detail_check")
	rejects(t, "private_ip with a mask", machineSQL(l, "kind, item_id, state, private_ip", "'lab', 'a/b', 'ready', '10.213.0.0/29'"), "machines_private_ip_check")
	rejects(t, "private_ip v6", machineSQL(l, "kind, item_id, state, private_ip", "'lab', 'a/b', 'ready', '::1'"), "machines_private_ip_check")
	rejects(t, "org without learner", "INSERT INTO machines (org_id, kind, state) SELECT id, 'lab', 'warm' FROM orgs LIMIT 1", "machines_owner_pair")
	rejects(t, "learner without org", "INSERT INTO machines (learner_id, kind, state, item_id) VALUES ('"+l+"', 'lab', 'ready', 'a/b')", "machines_owner_pair")
	rejects(t, "lab with a learner needs an item", machineSQL(l, "kind, state", "'lab', 'ready'"), "machines_lab_has_item")
	rejects(t, "end_reason missing when stopping", machineSQL(l, "kind, item_id, state", "'lab', 'a/b', 'stopping'"), "machines_end_reason_set")
	rejects(t, "end_reason on a live row", machineSQL(l, "kind, item_id, state, end_reason", "'lab', 'a/b', 'ready', 'stopped'"), "machines_end_reason_set")
	rejects(t, "ended_at on stopping", machineSQL(l, "kind, item_id, state, end_reason, ended_at", "'lab', 'a/b', 'stopping', 'stopped', now()"), "machines_ended_at_final")
	rejects(t, "destroyed without ended_at", machineSQL(l, "kind, item_id, state, end_reason", "'lab', 'a/b', 'destroyed', 'stopped'"), "machines_ended_at_final")
	rejects(t, "failed with a destroyed reason", machineSQL(l, "kind, item_id, state, end_reason, ended_at", "'lab', 'a/b', 'failed', 'expired', now()"), "machines_failed_reason")
	rejects(t, "destroyed with a failed reason", machineSQL(l, "kind, item_id, state, end_reason, ended_at", "'lab', 'a/b', 'destroyed', 'setup', now()"), "machines_destroyed_reason")
	rejects(t, "absorbed row with a learner", machineSQL(l, "kind, item_id, state, end_reason, ended_at", "'lab', 'a/b', 'destroyed', 'absorbed', now()"), "machines_absorbed_is_pool")
	asOwner(t, "INSERT INTO machines (kind, state, end_reason, ended_at) VALUES ('lab', 'destroyed', 'absorbed', now())")
	asOwner(t, machineSQL(l, "kind, item_id, state, end_reason, ended_at", "'lab', 'a/b', 'failed', 'setup', now()"))
}

func TestMachinesOneActiveLabPerLearner(t *testing.T) {
	l := machinesLearner(t)
	const cols = "kind, item_id, state"
	asOwner(t, machineSQL(l, cols, "'lab', 'a/b', 'queued'"))
	for _, s := range []string{"queued", "preparing", "ready", "running", "paused"} {
		rejects(t, "second active lab as "+s, machineSQL(l, cols, "'lab', 'a/c', '"+s+"'"), "machines_one_active_lab_idx")
	}
	// Not active, so not counted: stopping (the next start never waits for a teardown), ended rows and exams.
	asOwner(t, machineSQL(l, cols+", end_reason", "'lab', 'a/b', 'stopping', 'stopped'"))
	asOwner(t, machineSQL(l, cols+", end_reason, ended_at", "'lab', 'a/b', 'destroyed', 'stopped', now()"))
	asOwner(t, machineSQL(l, cols+", end_reason, ended_at", "'lab', 'a/b', 'failed', 'lost', now()"))
	asOwner(t, machineSQL(l, "kind, item_id, state", "'exam', 'a/b', 'queued'"))
	// A pool row never counts, whoever owns the table.
	asOwner(t, "INSERT INTO machines (kind, state) VALUES ('lab', 'warm'), ('lab', 'warm')")
	// Once the active lab ends the learner may start again.
	asOwner(t, "UPDATE machines SET state = 'stopping', end_reason = 'stopped' WHERE state = 'queued' AND kind = 'lab'")
	asOwner(t, machineSQL(l, cols, "'lab', 'a/b', 'preparing'"))
}

func TestMachinesUniqueRunnerAndInstance(t *testing.T) {
	machinesLearner(t)
	const rid = "'0197a1b2-0000-7000-8000-000000000001'"
	asOwner(t, "INSERT INTO machines (kind, state, runner_id, instance_id) VALUES ('lab', 'warm', "+rid+", 'i-1')")
	rejects(t, "runner_id twice", "INSERT INTO machines (kind, state, runner_id) VALUES ('lab', 'warm', "+rid+")", "machines_runner_id_key")
	rejects(t, "instance_id twice", "INSERT INTO machines (kind, state, instance_id) VALUES ('lab', 'warm', 'i-1')", "machines_instance_id_key")
	asOwner(t, "INSERT INTO machines (kind, state) VALUES ('lab', 'creating'), ('lab', 'creating')")
}

func TestMachinesLearnerDeleteCascades(t *testing.T) {
	l := machinesLearner(t)
	asOwner(t, machineSQL(l, "kind, item_id, state", "'lab', 'a/b', 'ready'"))
	asOwner(t, "DELETE FROM learners WHERE id = '"+l+"'")
	if got := asOwner(t, "SELECT count(*) FROM machines"); got != "0" {
		t.Fatalf("machines after learner delete: %q", got)
	}
}

func TestPruneMachinesKeepsThirtyDays(t *testing.T) {
	l := machinesLearner(t)
	asOwner(t, machineSQL(l, "kind, item_id, state, end_reason, ended_at", "'lab', 'a/b', 'destroyed', 'stopped', now() - interval '31 days'"))
	asOwner(t, "INSERT INTO machines (kind, state, end_reason, ended_at) VALUES ('lab', 'destroyed', 'absorbed', now() - interval '29 days')")
	asOwner(t, machineSQL(l, "kind, item_id, state", "'lab', 'a/b', 'ready'"))
	if got := asOwner(t, "SELECT prune_machines()"); got != "1" {
		t.Fatalf("first prune: %q", got)
	}
	if got := asOwner(t, "SELECT prune_machines()"); got != "0" {
		t.Fatalf("second prune: %q", got)
	}
	if got := asOwner(t, "SELECT count(*) FROM machines"); got != "2" {
		t.Fatalf("rows kept: %q", got)
	}
	for _, role := range []string{"dojo_api", "dojo_admin", "public"} {
		if got := asOwner(t, "SELECT has_function_privilege('"+role+"', 'prune_machines()', 'EXECUTE')"); got != "f" {
			t.Fatalf("%s can execute prune_machines(): %q", role, got)
		}
	}
}

func TestMachinesQueuedRowsMayEndDirectly(t *testing.T) {
	l := machinesLearner(t)
	const cols = "kind, item_id, state"
	asOwner(t, machineSQL(l, cols, "'lab', 'a/b', 'queued'"))
	asOwner(t, "UPDATE machines SET state = 'destroyed', end_reason = 'canceled', ended_at = now() WHERE state = 'queued'")
	asOwner(t, machineSQL(l, cols, "'lab', 'a/b', 'queued'"))
	asOwner(t, "UPDATE machines SET state = 'failed', end_reason = 'queue_timeout', ended_at = now() WHERE state = 'queued'")
	if got := asOwner(t, "SELECT string_agg(state || '/' || end_reason, ',' ORDER BY end_reason) FROM machines"); got != "destroyed/canceled,failed/queue_timeout" {
		t.Fatalf("direct endings: %q", got)
	}
}

// R19: the pool row ends absorbed with its ids nulled first, then the learner's row takes them, in one
// transaction. The unique indexes are checked per statement, so the reverse order fails.
func TestMachinesAbsorptionOrder(t *testing.T) {
	l := machinesLearner(t)
	const rid = "'0197a1b2-0000-7000-8000-0000000000aa'"
	seed := func() {
		asOwner(t, "DELETE FROM machines")
		asOwner(t, "INSERT INTO machines (kind, state, runner_id, instance_id, private_ip, ready_at, expires_at) VALUES ('lab', 'warm', "+rid+", 'i-pool', '10.213.0.5', now(), now() + interval '1 hour')")
		asOwner(t, machineSQL(l, "kind, item_id, state, queued_at, expires_at", "'lab', 'a/b', 'queued', now(), now() + interval '30 minutes'"))
	}
	take := "UPDATE machines SET state = 'preparing', runner_id = " + rid + ", instance_id = 'i-pool', private_ip = '10.213.0.5', from_pool = true, step = 'boot', assigned_at = now(), expires_at = now() + interval '10 minutes' WHERE state = 'queued'"
	release := "UPDATE machines SET state = 'destroyed', end_reason = 'absorbed', ended_at = now(), runner_id = NULL, instance_id = NULL, private_ip = NULL WHERE state = 'warm'"

	seed()
	rejects(t, "learner row first", take, "machines_runner_id_key")
	rejects(t, "learner row first in one transaction", "BEGIN; "+take+"; "+release+"; COMMIT", "machines_runner_id_key")
	seed()
	asOwner(t, "BEGIN; "+release+"; "+take+"; COMMIT")
	if got := asOwner(t, "SELECT string_agg(state || '|' || coalesce(instance_id, '-') || '|' || from_pool, ',' ORDER BY state) FROM machines"); got != "destroyed|-|false,preparing|i-pool|true" {
		t.Fatalf("after absorption: %q", got)
	}
}
