//go:build integration

package catalogload_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kibanyadev/dojo/internal/storage"
)

const dayKey = "SELECT bundle_key FROM exam_variants WHERE id = 'support-l1/day-01'"

func examStat(t *testing.T, key string) (storage.Object, error) {
	t.Helper()
	return newStore(t).Stat(t.Context(), key)
}

func TestExamFreshLoad(t *testing.T) {
	wipe(t)
	mustLoad(t, fixture(t), v1, "4 tickets, 0 practice, 4 bundles uploaded, 0 reused; exams: 1 variants, 1 uploaded, 0 reused, 0 retired")

	if got := psql(t, "SELECT d.duration_s || ',' || d.pause_s || ',' || d.pass_items || ',' || d.test_out || ',' || d.catalog_version || ',' || jsonb_array_length(d.parts) || ',' || (d.parts->0->>'code') || ',' || (d.parts->0->>'title') "+
		"FROM exam_defs d JOIN roles r ON r.id = d.role_id WHERE r.slug = 'support-l1'"); got != "10800,900,4,true,"+v1+",4,ticket,A ticket from Javi" {
		t.Fatalf("def: %s", got)
	}
	if got := psql(t, "SELECT string_agg(code || ':' || kind || ':' || part || ':' || position, ',' ORDER BY position) FROM exam_items"); got !=
		"fixes:machine:ticket:1,reply:rubric:ticket:2,brief:rubric:brief:3,update:rubric:incident:4,handoff:rubric:handoff:5" {
		t.Fatalf("items: %s", got)
	}
	if got := psql(t, "SELECT count(*) || ',' || (retired_at IS NULL) || ',' || catalog_version || ',' || jsonb_array_length(defend) || ',' || (parts->'ticket'->'from'->>'name') || ',' || (rubrics->'reply'->0->>'id') || ',' || (rubrics->'reply'->0->>'required') "+
		"FROM exam_variants GROUP BY retired_at, catalog_version, defend, parts, rubrics"); got != "1,true,"+v1+",3,Javi,cause,true" {
		t.Fatalf("variant: %s", got)
	}
	key := psql(t, dayKey)
	if !strings.HasPrefix(key, "exams/support-l1/day-01/") || !strings.HasSuffix(key, ".tar.gz") {
		t.Fatalf("key: %s", key)
	}
	obj, err := examStat(t, key)
	if err != nil || itoa(obj.Size) != psql(t, "SELECT bundle_bytes FROM exam_variants") {
		t.Fatalf("object %s: %+v %v", key, obj, err)
	}
	if got := psql(t, "SELECT count(*) FROM catalog_items WHERE bundle_key LIKE 'exams/%'"); got != "0" {
		t.Fatalf("exam bundle among the ticket items: %s", got)
	}
}

func TestExamReloadReusesTheObject(t *testing.T) {
	wipe(t)
	dir := fixture(t)
	mustLoad(t, dir, v1, "exams: 1 variants, 1 uploaded, 0 reused, 0 retired")
	key := psql(t, dayKey)
	mustLoad(t, dir, v2, "exams: 1 variants, 0 uploaded, 1 reused, 0 retired")
	if got := psql(t, dayKey); got != key {
		t.Fatalf("key moved: %s -> %s", key, got)
	}
	if got := psql(t, "SELECT (SELECT count(*) FROM exam_defs) || ',' || (SELECT count(*) FROM exam_items) || ',' || (SELECT count(*) FROM exam_variants) || ',' || (SELECT bool_and(catalog_version = '"+v2+"') FROM exam_variants) || ',' || (SELECT bool_and(catalog_version = '"+v2+"') FROM exam_defs)"); got != "1,5,1,true,true" {
		t.Fatalf("after reload: %s", got)
	}
}

// addDay copies day-01 as day-02 with its own id.
func addDay(t *testing.T, dir string) {
	t.Helper()
	root := filepath.Join(dir, "exams", "support-l1")
	if out, err := exec.Command("cp", "-R", filepath.Join(root, "day-01"), filepath.Join(root, "day-02")).CombinedOutput(); err != nil {
		t.Fatalf("copy day: %v %s", err, out)
	}
	f := filepath.Join(root, "day-02", "variant.yaml")
	b, err := os.ReadFile(f)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f, []byte(strings.Replace(string(b), "support-l1/day-01", "support-l1/day-02", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	s := filepath.Join(root, "day-02", "setup.sh")
	sb, err := os.ReadFile(s)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s, append(sb, "# day two\n"...), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestMissingVariantIsRetiredNeverDeleted(t *testing.T) {
	wipe(t)
	dir := fixture(t)
	addDay(t, dir)
	mustLoad(t, dir, v1, "exams: 2 variants, 2 uploaded, 0 reused, 0 retired")
	oldKey := psql(t, "SELECT bundle_key FROM exam_variants WHERE id = 'support-l1/day-02'")

	if err := os.RemoveAll(filepath.Join(dir, "exams", "support-l1", "day-02")); err != nil {
		t.Fatal(err)
	}
	mustLoad(t, dir, v2, "exams: 1 variants, 0 uploaded, 1 reused, 1 retired")
	if got := psql(t, "SELECT id || ':' || (retired_at IS NOT NULL) FROM exam_variants ORDER BY id"); got != "support-l1/day-01:false\nsupport-l1/day-02:true" {
		t.Fatalf("variants: %q", got)
	}
	if _, err := examStat(t, oldKey); err != nil {
		t.Fatalf("retired variant's object is gone: %v", err)
	}

	// A second load does not re-retire it.
	mustLoad(t, dir, v1, "0 retired")

	// It returns with the same content: the retirement is cleared and the object is reused.
	addDay(t, dir)
	b, err := os.ReadFile(filepath.Join(dir, "exams", "support-l1", "day-02", "setup.sh"))
	if err != nil || len(b) == 0 {
		t.Fatal(err)
	}
	mustLoad(t, dir, v2, "exams: 2 variants, 0 uploaded, 2 reused, 0 retired")
	if got := psql(t, "SELECT count(*) FROM exam_variants WHERE retired_at IS NULL"); got != "2" {
		t.Fatalf("live variants: %s", got)
	}
}

func TestChangedVariantKeepsItsOldObject(t *testing.T) {
	wipe(t)
	dir := fixture(t)
	mustLoad(t, dir, v1, "exams: 1 variants, 1 uploaded")
	oldKey := psql(t, dayKey)

	setup := filepath.Join(dir, "exams", "support-l1", "day-01", "setup.sh")
	b, err := os.ReadFile(setup)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(setup, append(b, "# changed\n"...), 0o644); err != nil {
		t.Fatal(err)
	}
	vf := filepath.Join(dir, "exams", "support-l1", "day-01", "variant.yaml")
	vb, err := os.ReadFile(vf)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(vf, []byte(strings.Replace(string(vb), "Why did you", "How did you", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	mustLoad(t, dir, v2, "exams: 1 variants, 1 uploaded, 0 reused, 0 retired")
	newKey := psql(t, dayKey)
	if newKey == oldKey {
		t.Fatal("key did not change with the bundle")
	}
	if _, err := examStat(t, oldKey); err != nil {
		t.Fatalf("old exam bundle was deleted (R67): %v", err)
	}
	if _, err := examStat(t, newKey); err != nil {
		t.Fatalf("new exam bundle: %v", err)
	}
	if got := psql(t, "SELECT defend->>0 LIKE 'How did you%' FROM exam_variants"); got != "t" {
		t.Fatalf("defend not updated: %s", got)
	}
}

// Attempts read a snapshot (R67), so a load may change or drop what an exam is made of.
func TestExamItemsAndRulesFollowTheCatalog(t *testing.T) {
	wipe(t)
	dir := fixture(t)
	mustLoad(t, dir, v1, "exams: 1 variants")

	ef := filepath.Join(dir, "exams", "support-l1", "exam.yaml")
	b, err := os.ReadFile(ef)
	if err != nil {
		t.Fatal(err)
	}
	// Rubric items stay the variant's; drop the handoff item and part, which the variant also lists.
	vf := filepath.Join(dir, "exams", "support-l1", "day-01", "variant.yaml")
	vb, err := os.ReadFile(vf)
	if err != nil {
		t.Fatal(err)
	}
	e := strings.Replace(string(b), "pass_items: 4", "pass_items: 3", 1)
	e = dropLines(e, "code: handoff")
	v := dropBlock(string(vb), "  handoff:")
	if e == string(b) || v == string(vb) {
		t.Fatal("the fixture edit changed nothing")
	}
	if err := os.WriteFile(ef, []byte(e), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(vf, []byte(v), 0o644); err != nil {
		t.Fatal(err)
	}
	mustLoad(t, dir, v2, "exams: 1 variants")
	if got := psql(t, "SELECT d.pass_items || ',' || jsonb_array_length(d.parts) || ',' || (SELECT count(*) FROM exam_items) || ',' || (SELECT max(position) FROM exam_items) FROM exam_defs d"); got != "3,3,4,4" {
		t.Fatalf("rules: %s", got)
	}
}

func TestDroppedExamRetiresItsVariantsAndKeepsThem(t *testing.T) {
	wipe(t)
	dir := fixture(t)
	mustLoad(t, dir, v1, "exams: 1 variants")
	if err := os.RemoveAll(filepath.Join(dir, "exams", "support-l1")); err != nil {
		t.Fatal(err)
	}
	key := psql(t, dayKey)
	mustLoad(t, dir, v2, "exams: 0 variants, 0 uploaded, 0 reused, 1 retired")
	if got := psql(t, "SELECT (SELECT count(*) FROM exam_defs) || ',' || (SELECT count(*) FROM exam_items) || ',' || (SELECT count(*) FROM exam_variants WHERE retired_at IS NOT NULL)"); got != "0,0,1" {
		t.Fatalf("after dropping the exam: %s", got)
	}
	if _, err := examStat(t, key); err != nil {
		t.Fatalf("object deleted: %v", err)
	}
}

func TestRoleWithAnExamAndNoVariantLoads(t *testing.T) {
	wipe(t)
	dir := fixture(t)
	if err := os.RemoveAll(filepath.Join(dir, "exams", "support-l1", "day-01")); err != nil {
		t.Fatal(err)
	}
	mustLoad(t, dir, v1, "exams: 0 variants, 0 uploaded, 0 reused, 0 retired")
	if got := psql(t, "SELECT (SELECT count(*) FROM exam_defs) || ',' || (SELECT count(*) FROM exam_variants)"); got != "1,0" {
		t.Fatalf("no-variant exam: %s", got)
	}
}

func TestBadExamLoadChangesNothing(t *testing.T) {
	wipe(t)
	dir := fixture(t)
	mustLoad(t, dir, v1, "exams: 1 variants")
	ef := filepath.Join(dir, "exams", "support-l1", "exam.yaml")
	b, err := os.ReadFile(ef)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ef, []byte(strings.Replace(string(b), "duration_minutes: 180", "duration_minutes: 241", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := load(t, dir, v2)
	if err == nil || !strings.Contains(out, "duration_minutes") {
		t.Fatalf("want a refusal naming duration_minutes, got %v\n%s", err, out)
	}
	if got := psql(t, "SELECT duration_s || ',' || catalog_version FROM exam_defs"); got != "10800,"+v1 {
		t.Fatalf("def changed: %s", got)
	}
}

func dropLines(s, contains string) string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if !strings.Contains(l, contains) {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}

// dropBlock removes the line equal to head and the more indented lines under it.
func dropBlock(s, head string) string {
	var out []string
	skip := false
	for _, l := range strings.Split(s, "\n") {
		switch {
		case l == head:
			skip = true
		case skip && strings.HasPrefix(l, "    "):
		default:
			skip = false
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}

func TestRoleWithExamVariantsIsNotDropped(t *testing.T) {
	wipe(t)
	dir := fixture(t)
	mustLoad(t, dir, v1, "exams: 1 variants")
	sha := strings.Repeat("a", 64)
	psql(t, "INSERT INTO roles (org_id, slug, title, summary, kind, has_exam) SELECT id, 'zz-gone', 'T', 's', 'role', true FROM orgs WHERE slug = 'public'; "+
		"INSERT INTO exam_variants (id, org_id, role_id, catalog_version, parts, rubrics, defend, bundle_key, bundle_sha256, bundle_bytes) "+
		"SELECT 'zz-gone/day-01', o.id, r.id, '"+v1+"', '{}', '{}', '[\"a\",\"b\",\"c\"]', 'exams/zz-gone/day-01/"+sha+".tar.gz', '"+sha+"', 1 "+
		"FROM orgs o, roles r WHERE o.slug = 'public' AND r.slug = 'zz-gone'")
	out, err := load(t, dir, v2)
	if err == nil || !strings.Contains(out, "roles with exam variants would disappear: zz-gone/day-01") {
		t.Fatalf("want a named refusal, got %v\n%s", err, out)
	}
	if got := psql(t, "SELECT count(*) FROM roles WHERE slug = 'zz-gone'"); got != "1" {
		t.Fatalf("role gone: %s", got)
	}
}
