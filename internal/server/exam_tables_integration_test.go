//go:build integration

package server_test

import (
	"strings"
	"testing"
)

const examSHA = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func examFixtureCleanup(t *testing.T) {
	t.Helper()
	clean := func() {
		asOwner(t, "DELETE FROM exam_variants WHERE id LIKE 'et-%'")
		asOwner(t, "DELETE FROM exam_defs WHERE role_id IN (SELECT id FROM roles WHERE slug LIKE 'et-%')")
		asOwner(t, "DELETE FROM roles WHERE slug LIKE 'et-%'")
	}
	clean()
	t.Cleanup(clean)
}

// TestExamContentChecks covers the CHECKs and keys of migration 00037 (design 3.13).
func TestExamContentChecks(t *testing.T) {
	examFixtureCleanup(t)
	asOwner(t, "INSERT INTO roles (org_id, slug, title, summary, kind, has_exam) SELECT id, 'et-role', 'T', 's', 'role', true FROM orgs WHERE slug = 'public'")

	def := func(vals string) string {
		return "INSERT INTO exam_defs (org_id, role_id, catalog_version, duration_s, pause_s, pass_items, parts) " +
			"SELECT o.id, r.id, '" + ctVersion + "', " + vals + " FROM orgs o, roles r WHERE o.slug = 'public' AND r.slug = 'et-role'"
	}
	const okParts = `'[{"code":"a","title":"A"}]'::jsonb`
	rejects(t, "duration under 30 minutes", def("1740, 900, 1, "+okParts), "exam_defs_duration_s_check")
	rejects(t, "duration over 240 minutes", def("14460, 900, 1, "+okParts), "exam_defs_duration_s_check")
	rejects(t, "pause over 30 minutes", def("10800, 1860, 1, "+okParts), "exam_defs_pause_s_check")
	rejects(t, "pass_items zero", def("10800, 900, 0, "+okParts), "exam_defs_pass_items_check")
	rejects(t, "pass_items nine", def("10800, 900, 9, "+okParts), "exam_defs_pass_items_check")
	rejects(t, "parts empty", def("10800, 900, 1, '[]'::jsonb"), "exam_defs_parts_check")
	rejects(t, "parts not an array", def("10800, 900, 1, '{}'::jsonb"), "exam_defs_parts_check")
	rejects(t, "parts seven", def("10800, 900, 1, '[1,2,3,4,5,6,7]'::jsonb"), "exam_defs_parts_check")
	asOwner(t, def("14400, 1800, 8, "+okParts))
	rejects(t, "one def per role", def("10800, 900, 1, "+okParts), "exam_defs_role_id_key")
	asOwner(t, "UPDATE exam_defs SET duration_s = 10800, pause_s = 900, pass_items = 1 WHERE role_id = (SELECT id FROM roles WHERE slug = 'et-role')")

	item := func(code, kind, part, title, pos string) string {
		return "INSERT INTO exam_items (org_id, role_id, code, kind, part, title, position) SELECT o.id, r.id, '" + code + "', '" + kind +
			"', '" + part + "', '" + title + "', " + pos + " FROM orgs o, roles r WHERE o.slug = 'public' AND r.slug = 'et-role'"
	}
	rejects(t, "item kind", item("fixes", "essay", "a", "T", "1"), "exam_items_kind_check")
	rejects(t, "item code uppercase", item("Fixes", "machine", "a", "T", "1"), "exam_items_code_check")
	rejects(t, "item code over 24", item(strings.Repeat("a", 25), "machine", "a", "T", "1"), "exam_items_code_check")
	rejects(t, "item title empty", item("fixes", "machine", "a", "", "1"), "exam_items_title_check")
	rejects(t, "item title over 80", item("fixes", "machine", "a", strings.Repeat("t", 81), "1"), "exam_items_title_check")
	rejects(t, "item position nine", item("fixes", "machine", "a", "T", "9"), "exam_items_position_check")
	asOwner(t, item("fixes", "machine", "a", "T", "1"))
	rejects(t, "item code twice", item("fixes", "rubric", "a", "T", "2"), "exam_items_role_code_key")
	rejects(t, "item position twice", item("reply", "rubric", "a", "T", "1"), "exam_items_role_position_key")
	rejects(t, "item without def", "INSERT INTO exam_items (org_id, role_id, code, kind, part, title, position) "+
		"SELECT o.id, gen_random_uuid(), 'x', 'machine', 'a', 'T', 1 FROM orgs o WHERE o.slug = 'public'", "exam_items_role_id_fkey")

	variant := func(id, vals string) string {
		return "INSERT INTO exam_variants (id, org_id, role_id, catalog_version, parts, rubrics, defend, bundle_key, bundle_sha256, bundle_bytes) " +
			"SELECT '" + id + "', o.id, r.id, '" + ctVersion + "', " + vals + " FROM orgs o, roles r WHERE o.slug = 'public' AND r.slug = 'et-role'"
	}
	const (
		okDefend = `'["a","b","c"]'::jsonb`
		okKey    = "'exams/et-role/day-01/" + examSHA + ".tar.gz'"
	)
	good := func(defend, key, sha, n string) string {
		return `'{}'::jsonb, '{}'::jsonb, ` + defend + ", " + key + ", '" + sha + "', " + n
	}
	rejects(t, "variant id shape", variant("ET/Bad", good(okDefend, "'exams/ET/Bad/"+examSHA+".tar.gz'", examSHA, "1")), "exam_variants_id_check")
	rejects(t, "variant id without a variant part", variant("et-role", good(okDefend, "'exams/et-role/"+examSHA+".tar.gz'", examSHA, "1")), "exam_variants_id_check")
	rejects(t, "defend two", variant("et-role/day-01", good(`'["a","b"]'::jsonb`, okKey, examSHA, "1")), "exam_variants_defend_check")
	rejects(t, "defend four", variant("et-role/day-01", good(`'["a","b","c","d"]'::jsonb`, okKey, examSHA, "1")), "exam_variants_defend_check")
	rejects(t, "defend not an array", variant("et-role/day-01", good(`'{}'::jsonb`, okKey, examSHA, "1")), "exam_variants_defend_check")
	rejects(t, "parts not an object", variant("et-role/day-01", `'[]'::jsonb, '{}'::jsonb, `+okDefend+", "+okKey+", '"+examSHA+"', 1"), "exam_variants_parts_check")
	rejects(t, "rubrics not an object", variant("et-role/day-01", `'{}'::jsonb, '[]'::jsonb, `+okDefend+", "+okKey+", '"+examSHA+"', 1"), "exam_variants_rubrics_check")
	rejects(t, "sha uppercase", variant("et-role/day-01", good(okDefend, "'exams/et-role/day-01/"+strings.ToUpper(examSHA)+".tar.gz'", strings.ToUpper(examSHA), "1")), "bundle_sha256")
	rejects(t, "bundle over 1 MiB", variant("et-role/day-01", good(okDefend, okKey, examSHA, "1048577")), "bundle_bytes")
	rejects(t, "bundle empty", variant("et-role/day-01", good(okDefend, okKey, examSHA, "0")), "bundle_bytes")
	rejects(t, "bundle key under bundles/", variant("et-role/day-01", good(okDefend, "'bundles/et-role/day-01/"+examSHA+".tar.gz'", examSHA, "1")), "exam_variants_bundle_key_shape")
	rejects(t, "bundle key of another hash", variant("et-role/day-01", good(okDefend, "'exams/et-role/day-01/"+strings.Repeat("a", 64)+".tar.gz'", examSHA, "1")), "exam_variants_bundle_key_shape")
	asOwner(t, variant("et-role/day-01", good(okDefend, okKey, examSHA, "1048576")))
	rejects(t, "variant id twice", variant("et-role/day-01", good(okDefend, okKey, examSHA, "1")), "exam_variants_pkey")

	// A variant outlives its def (R49): dropping the def and its items leaves the variant.
	asOwner(t, "DELETE FROM exam_defs WHERE role_id = (SELECT id FROM roles WHERE slug = 'et-role')")
	if got := asOwner(t, "SELECT (SELECT count(*) FROM exam_items WHERE role_id = (SELECT id FROM roles WHERE slug = 'et-role')) || ',' || (SELECT count(*) FROM exam_variants WHERE id = 'et-role/day-01')"); got != "0,1" {
		t.Fatalf("after dropping the def: %s", got)
	}
}
