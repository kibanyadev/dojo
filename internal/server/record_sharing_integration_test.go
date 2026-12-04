//go:build integration

package server_test

import (
	"strings"
	"testing"
)

// TestRecordSharingChecks covers the CHECKs and keys of migration 00041 (design 3.13, R63, R64, R69).
func TestRecordSharingChecks(t *testing.T) {
	l := machinesLearner(t)
	set := func(assign string) string { return "UPDATE learners SET " + assign + " WHERE id = '" + l + "'" }
	t.Cleanup(func() {
		asOwner(t, set("record_shared = false, record_token_hash = NULL, record_name = NULL"))
		asOwner(t, "DELETE FROM record_items WHERE learner_id = '"+l+"'")
	})

	if got := asOwner(t, "SELECT record_shared || ',' || (record_token_hash IS NULL) || ',' || (record_name IS NULL) FROM learners WHERE id = '"+l+"'"); got != "false,true,true" {
		t.Fatalf("defaults: %q", got)
	}

	hash := "decode('" + strings.Repeat("ab", 32) + "', 'hex')"
	rejects(t, "shared without a hash", set("record_shared = true"), "learners_record_shared_token")
	rejects(t, "hash without shared", set("record_token_hash = "+hash), "learners_record_shared_token")
	rejects(t, "hash of the wrong length", set("record_shared = true, record_token_hash = '\\x00'::bytea"), "record_token_hash_check")
	asOwner(t, set("record_shared = true, record_token_hash = "+hash))
	asOwner(t, set("record_shared = false, record_token_hash = NULL"))

	rejects(t, "name empty", set("record_name = ''"), "learners_record_name_valid")
	rejects(t, "name over 40", set("record_name = '"+strings.Repeat("a", 41)+"'"), "learners_record_name_valid")
	rejects(t, "name with leading space", set("record_name = ' Ana'"), "learners_record_name_valid")
	rejects(t, "name with trailing space", set("record_name = 'Ana '"), "learners_record_name_valid")
	rejects(t, "name with a newline", set("record_name = 'Ana'||chr(10)||'B'"), "learners_record_name_valid")
	rejects(t, "name with a tab", set("record_name = 'Ana'||chr(9)||'B'"), "learners_record_name_valid")
	asOwner(t, set("record_name = '"+strings.Repeat("a", 40)+"'"))
	asOwner(t, set("record_name = 'Ana María'"))
	asOwner(t, set("record_name = NULL"))

	// One link per hash: a second learner cannot take the same one.
	t.Cleanup(func() { asOwner(t, "DELETE FROM learners WHERE github_id = 987654") })
	asOwner(t, "DELETE FROM learners WHERE github_id = 987654")
	other := strings.Fields(asOwner(t, "INSERT INTO learners (org_id, github_id, github_login, username, age_confirmed_at, terms_accepted_at, terms_version) "+
		"SELECT id, 987654, 'record-it', 'record-it', now(), now(), '2026-11-20' FROM orgs WHERE slug = 'public' RETURNING id"))[0]
	asOwner(t, set("record_shared = true, record_token_hash = "+hash))
	rejects(t, "hash unique", "UPDATE learners SET record_shared = true, record_token_hash = "+hash+" WHERE id = '"+other+"'",
		"learners_record_token_hash_idx")
}

func TestRecordItems(t *testing.T) {
	l := machinesLearner(t)
	const item = "rs-role/a"
	clean := func() {
		asOwner(t, "DELETE FROM record_items WHERE learner_id = '"+l+"'")
		asOwner(t, "DELETE FROM catalog_items WHERE id = '"+item+"'")
		asOwner(t, "DELETE FROM roles WHERE slug = 'rs-role'")
	}
	clean()
	t.Cleanup(clean)
	asOwner(t, "INSERT INTO roles (org_id, slug, title, kind, has_exam) SELECT id, 'rs-role', 'R', 'role', false FROM orgs WHERE slug = 'public'")
	asOwner(t, "INSERT INTO catalog_items (id, org_id, role_id, kind, position, title, est_minutes, catalog_version, brief, hints, bundle_key, bundle_sha256, bundle_bytes) "+
		"SELECT '"+item+"', o.id, r.id, 'ticket', 1, 'T', 5, '0123456789ab', 'brief', ARRAY['h'], 'bundles/"+item+"/x.tar.gz', '"+examSHA+"', 100 "+
		"FROM orgs o, roles r WHERE o.slug = 'public' AND r.slug = 'rs-role'")
	ins := func(ref string) string {
		return "INSERT INTO record_items (org_id, learner_id, ref) SELECT org_id, id, '" + ref + "' FROM learners WHERE id = '" + l + "'"
	}
	asOwner(t, ins(item))
	if got := asOwner(t, "SELECT shown FROM record_items WHERE learner_id = '"+l+"'"); got != "t" {
		t.Fatalf("shown default: %q", got)
	}
	rejects(t, "ref twice", ins(item), "record_items_pkey")
	rejects(t, "unknown ref", ins("zz-none/zz"), "record_items_ref_fkey")

	// A shown item pins its catalog row; the learner's delete takes the record_items row with it.
	rejects(t, "catalog item in use", "DELETE FROM catalog_items WHERE id = '"+item+"'", "record_items_ref_fkey")
	asOwner(t, "DELETE FROM learners WHERE id = '"+l+"'")
	if got := asOwner(t, "SELECT count(*) FROM record_items WHERE ref = '"+item+"'"); got != "0" {
		t.Fatalf("record_items after the learner's delete: %q", got)
	}
}
