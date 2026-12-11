//go:build integration

package server_test

import (
	"os"
	"strings"
	"testing"
)

// Migration 00045 (design 3.14, R82): teardown_jobs and prune_teardown_jobs(). Fixtures come from guardsFixture and
// tombFixture; the grants are in grantCases.

func TestTeardownJobsShapeAndAttemptDelete(t *testing.T) {
	l := tombFixture(t)
	id := egAttempt(t, l, egSub, egSubV)
	t.Cleanup(func() { asOwner(t, "DELETE FROM teardown_jobs WHERE resource_id LIKE 'tj-it-%'") })

	out, err := egAPI(t, "INSERT INTO teardown_jobs (kind, resource_id, attempt_id) VALUES ('disk', 'tj-it-1', '"+id+"')")
	egExpect(t, out, err, "")
	for _, c := range []struct{ name, sql, want string }{
		{"duplicate resource", "INSERT INTO teardown_jobs (kind, resource_id) VALUES ('disk', 'tj-it-1')", "teardown_jobs_kind_resource_key"},
		{"unknown kind", "INSERT INTO teardown_jobs (kind, resource_id) VALUES ('snapshot', 'tj-it-2')", "teardown_jobs_kind_check"},
		{"empty resource", "INSERT INTO teardown_jobs (kind, resource_id) VALUES ('disk', '')", "teardown_jobs_resource_id_check"},
		{"long resource", "INSERT INTO teardown_jobs (kind, resource_id) VALUES ('disk', repeat('a', 129))", "teardown_jobs_resource_id_check"},
		{"long error", "UPDATE teardown_jobs SET last_error = repeat('a', 501) WHERE resource_id = 'tj-it-1'", "teardown_jobs_last_error_check"},
		{"negative tries", "UPDATE teardown_jobs SET tries = -1 WHERE resource_id = 'tj-it-1'", "teardown_jobs_tries_check"},
		{"done and scheduled", "UPDATE teardown_jobs SET done_at = now(), next_at = now() WHERE resource_id = 'tj-it-1'", "teardown_jobs_done_not_scheduled"},
	} {
		t.Run(c.name, func(t *testing.T) {
			out, err := egOwner(t, c.sql)
			egExpect(t, out, err, c.want)
		})
	}

	// Deleting the learner cascades to the attempt and nulls the row's attempt_id; the row stays (R82).
	if got := asOwner(t, "SELECT delete_learner('"+l+"')"); got != "t" {
		t.Fatalf("delete_learner: %q", got)
	}
	if got := asOwner(t, "SELECT coalesce(attempt_id::text, 'null') FROM teardown_jobs WHERE resource_id = 'tj-it-1'"); got != "null" {
		t.Fatalf("attempt_id after delete: %q", got)
	}
}

func TestPruneTeardownJobs(t *testing.T) {
	t.Cleanup(func() { asOwner(t, "DELETE FROM teardown_jobs WHERE resource_id LIKE 'tj-it-%'") })
	asOwner(t, "DELETE FROM teardown_jobs WHERE resource_id LIKE 'tj-it-%'")
	asOwner(t, "INSERT INTO teardown_jobs (kind, resource_id, done_at) VALUES "+
		"('disk', 'tj-it-old', now() - interval '31 days'), ('disk', 'tj-it-new', now() - interval '29 days')")
	asOwner(t, "INSERT INTO teardown_jobs (kind, resource_id, next_at, tries) VALUES ('disk', 'tj-it-open', now() - interval '90 days', 7)")
	if got := asOwner(t, "SELECT prune_teardown_jobs()"); got != "1" {
		t.Fatalf("first prune: %q, want 1", got)
	}
	if got := asOwner(t, "SELECT prune_teardown_jobs()"); got != "0" {
		t.Fatalf("second prune: %q, want 0", got)
	}
	if got := asOwner(t, "SELECT string_agg(resource_id, ',' ORDER BY resource_id) FROM teardown_jobs WHERE resource_id LIKE 'tj-it-%'"); got != "tj-it-new,tj-it-open" {
		t.Fatalf("rows kept: %q", got)
	}
	for _, role := range []string{"dojo_api", "dojo_admin", "public"} {
		if got := asOwner(t, "SELECT has_function_privilege('"+role+"', 'prune_teardown_jobs()', 'EXECUTE')"); got != "f" {
			t.Fatalf("%s can execute prune_teardown_jobs(): %q", role, got)
		}
	}
	if got := asOwner(t, "SELECT proconfig::text FROM pg_proc WHERE proname = 'prune_teardown_jobs'"); !strings.Contains(got, "search_path=pg_catalog, public") {
		t.Fatalf("prune_teardown_jobs proconfig: %q", got)
	}
	nightly, err := os.ReadFile("../../db/jobs/nightly.sql")
	if err != nil || !strings.Contains(string(nightly), "SELECT prune_teardown_jobs()") {
		t.Fatalf("nightly.sql does not call prune_teardown_jobs(): %v", err)
	}
}
