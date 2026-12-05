//go:build integration

package admin_test

import (
	"context"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/kibanyadev/dojo/internal/admin"
	"github.com/kibanyadev/dojo/internal/flags"
)

// flagState stores known values for the flags the tests touch and restores the originals after.
func flagState(t *testing.T, want map[string]string) {
	t.Helper()
	orig := map[string]string{}
	for k := range want {
		orig[k] = psqlAsOwner(t, "SELECT value::text FROM system_flags WHERE key = '"+k+"'")
	}
	set := func(m map[string]string) {
		// sorted so hosted_labs_open is restored (closed) before warm_pool_size refills
		for _, k := range slices.Sorted(maps.Keys(m)) {
			v := m[k]
			psqlAsOwner(t, "UPDATE system_flags SET value = '"+v+"'::jsonb WHERE key = '"+k+"'")
		}
	}
	if _, ok := want["exam_warm_pool_size"]; ok {
		// The compose API's pool step refills warm exam rows (real containers) while the pool flag is above 0, and the
		// restore does not remove them: its inserts fail in the database for the length of the test.
		psqlAsOwner(t, `CREATE OR REPLACE FUNCTION it_admin_quiet_pool() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF current_setting('application_name') = 'dojo-api' AND NEW.learner_id IS NULL THEN
    RAISE EXCEPTION 'it_admin_quiet_pool: the pool step is quiet in this test';
  END IF;
  RETURN NEW;
END $$`)
		psqlAsOwner(t, "DROP TRIGGER IF EXISTS it_admin_quiet_pool ON machines")
		psqlAsOwner(t, "CREATE TRIGGER it_admin_quiet_pool BEFORE INSERT ON machines FOR EACH ROW EXECUTE FUNCTION it_admin_quiet_pool()")
		t.Cleanup(func() { psqlAsOwner(t, "DROP TRIGGER IF EXISTS it_admin_quiet_pool ON machines") })
	}
	set(want)
	t.Cleanup(func() { set(orig) })
}

// foreignFlag seeds a key outside the registry and removes it after.
func foreignFlag(t *testing.T) {
	t.Helper()
	psqlAsOwner(t, "INSERT INTO system_flags (key, value) VALUES ('zz_other_flag', '250') ON CONFLICT DO NOTHING")
	t.Cleanup(func() { psqlAsOwner(t, "DELETE FROM system_flags WHERE key = 'zz_other_flag'") })
}

func flagValue(t *testing.T, key string) string {
	return psqlAsOwner(t, "SELECT value::text FROM system_flags WHERE key = '"+key+"'")
}

func flagAudits(t *testing.T) string {
	return psqlAsOwner(t, "SELECT count(*) FROM admin_audit WHERE action = 'flag.set'")
}

func postFlag(b *operatorBrowser, key string, form url.Values, hdr map[string]string) (int, string) {
	b.t.Helper()
	req, err := http.NewRequest(http.MethodPost, adminURL(b.t)+"/flags/"+key, strings.NewReader(form.Encode()))
	if err != nil {
		b.t.Fatal(err)
	}
	req.Host = admin.Host
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := b.c.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

func TestFlagsListShowsEveryKeyAndTheLastChange(t *testing.T) {
	flagState(t, map[string]string{"free_hosted_h": "10"})
	foreignFlag(t)
	b := signedInBrowser(t)
	_, body := b.admin(http.MethodGet, "/flags")
	for _, d := range flags.All() {
		if !strings.Contains(body, "<code>"+d.Key+"</code>") {
			t.Errorf("list lacks %s", d.Key)
		}
	}
	// zz_other_flag is seeded here and outside the registry.
	if !strings.Contains(body, "<code>zz_other_flag</code>") || strings.Contains(body, `href="/flags/zz_other_flag"`) || !strings.Contains(body, "Not editable here") {
		t.Errorf("a key outside the registry is not read-only: %s", body)
	}
	if got := psqlAsOwner(t, "SELECT count(*) FROM admin_audit WHERE operator_login = 'ada'"); got != "0" {
		t.Fatalf("reading wrote %s audit rows", got)
	}
	resp := postFlagOK(t, b, "free_hosted_h", "10", "12", "spend check")
	if resp != http.StatusSeeOther {
		t.Fatalf("change: %d", resp)
	}
	_, body = b.admin(http.MethodGet, "/flags")
	if !strings.Contains(body, "ada, ") || !strings.Contains(body, ": spend check") || !strings.Contains(body, "<code>12</code>") {
		t.Fatalf("last change missing: %s", body)
	}
}

func postFlagOK(t *testing.T, b *operatorBrowser, key, expected, value, reason string) int {
	t.Helper()
	code, _ := postFlag(b, key, url.Values{"csrf_token": {b.csrf()}, "expected": {expected}, "value": {value}, "reason": {reason}}, nil)
	return code
}

func TestFlagChangeWritesTheValueAndItsAuditRow(t *testing.T) {
	flagState(t, map[string]string{"hosted_labs_open": "false", "free_hosted_h": "10", "warm_pool_size": "0"})
	b := signedInBrowser(t)

	code, _ := postFlag(b, "hosted_labs_open", url.Values{"csrf_token": {b.csrf()}, "expected": {"false"}, "value": {"false", "true"}, "reason": {"  open for pre  "}}, nil)
	if code != http.StatusSeeOther {
		t.Fatalf("bool change: %d", code)
	}
	if got := flagValue(t, "hosted_labs_open"); got != "true" {
		t.Fatalf("value = %s", got)
	}
	row := psqlAsOwner(t, "SELECT operator_login, target_type, target_id, reason, before::text, after::text FROM admin_audit WHERE action = 'flag.set'")
	if want := `ada|flag|hosted_labs_open|open for pre|{"value": false}|{"value": true}`; row != want {
		t.Fatalf("audit row = %q, want %q", row, want)
	}
	if got := psqlAsOwner(t, "SELECT updated_at > now() - interval '1 minute' FROM system_flags WHERE key = 'hosted_labs_open'"); got != "t" {
		t.Fatalf("updated_at not set: %s", got)
	}
	if code := postFlagOK(t, b, "free_hosted_h", "10", "7", "less"); code != http.StatusSeeOther || flagValue(t, "free_hosted_h") != "7" {
		t.Fatalf("int change: %d %s", code, flagValue(t, "free_hosted_h"))
	}
	if got := flagAudits(t); got != "2" {
		t.Fatalf("audit rows = %s", got)
	}
}

func TestFlagChangeRefusals(t *testing.T) {
	flagState(t, map[string]string{"free_hosted_h": "10", "supporter_soft_cap_h": "60", "supporter_hard_cap_h": "100",
		"max_concurrent_machines": "10", "max_exam_machines": "4", "exam_warm_pool_size": "2"})
	foreignFlag(t)
	b := signedInBrowser(t)
	tok := b.csrf()
	tests := []struct {
		name, key, expected, value, reason string
		code                               int
		msg                                string
	}{
		{"stale", "free_hosted_h", "9", "5", "x", http.StatusConflict, "Someone changed this flag since you opened it. It is now 10."},
		{"out of range", "free_hosted_h", "10", "101", "x", http.StatusBadRequest, "That value is out of range (0 to 100)."},
		{"negative", "free_hosted_h", "10", "-1", "x", http.StatusBadRequest, "out of range"},
		{"not a number", "free_hosted_h", "10", "ten", "x", http.StatusBadRequest, "Enter a whole number"},
		{"soft above hard", "supporter_soft_cap_h", "60", "101", "x", http.StatusBadRequest, "The soft cap cannot be above the hard cap (100)."},
		{"hard below soft", "supporter_hard_cap_h", "100", "59", "x", http.StatusBadRequest, "The hard cap cannot be below the soft cap (60)."},
		{"slots above the ceiling", "max_exam_machines", "4", "11", "x", http.StatusBadRequest, "The exam slots cannot be above the machine ceiling (10)."},
		{"slots below the pool", "max_exam_machines", "4", "1", "x", http.StatusBadRequest, "The exam slots cannot be below the exam warm pool (2)."},
		{"pool above the slots", "exam_warm_pool_size", "2", "5", "x", http.StatusBadRequest, "The exam warm pool cannot be above the exam slots (4)."},
		{"ceiling below the slots", "max_concurrent_machines", "10", "3", "x", http.StatusBadRequest, "The machine ceiling cannot be below the exam slots (4)."},
		{"missing reason", "free_hosted_h", "10", "5", "", http.StatusBadRequest, "Write a reason."},
		{"same value", "free_hosted_h", "10", "10", "x", http.StatusBadRequest, "already the value"},
		{"not in the registry", "zz_other_flag", "250", "1", "x", http.StatusForbidden, ""},
		{"unknown key", "no_such_flag", "1", "1", "x", http.StatusNotFound, ""},
	}
	before := map[string]string{"free_hosted_h": "10", "supporter_soft_cap_h": "60", "supporter_hard_cap_h": "100", "zz_other_flag": flagValue(t, "zz_other_flag"),
		"max_concurrent_machines": "10", "max_exam_machines": "4", "exam_warm_pool_size": "2"}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			code, body := postFlag(b, tt.key, url.Values{"csrf_token": {tok}, "expected": {tt.expected}, "value": {tt.value}, "reason": {tt.reason}}, nil)
			if code != tt.code || !strings.Contains(body, tt.msg) {
				t.Fatalf("got %d %s", code, body)
			}
		})
	}
	for k, v := range before {
		if got := flagValue(t, k); got != v {
			t.Errorf("%s changed to %s", k, got)
		}
	}
	if got := flagAudits(t); got != "0" {
		t.Fatalf("refusals wrote %s audit rows", got)
	}
}

func TestFlagChangeGuard(t *testing.T) {
	flagState(t, map[string]string{"free_hosted_h": "10"})
	b := signedInBrowser(t)
	form := func(tok string) url.Values {
		return url.Values{"csrf_token": {tok}, "expected": {"10"}, "value": {"5"}, "reason": {"x"}}
	}
	for name, c := range map[string]struct {
		tok string
		hdr map[string]string
	}{
		"bad token":  {"nope", nil},
		"cross-site": {b.csrf(), map[string]string{"Sec-Fetch-Site": "cross-site"}},
		"null alone": {b.csrf(), map[string]string{"Origin": "null"}},
		"other port": {b.csrf(), map[string]string{"Origin": "http://127.0.0.1:9999"}},
	} {
		if code, _ := postFlag(b, "free_hosted_h", form(c.tok), c.hdr); code != http.StatusForbidden {
			t.Errorf("%s: %d", name, code)
		}
	}
	if flagValue(t, "free_hosted_h") != "10" || flagAudits(t) != "0" {
		t.Fatal("a refused post changed something")
	}
	// Chrome under no-referrer: Origin null vouched by Sec-Fetch-Site.
	if code, _ := postFlag(b, "free_hosted_h", form(b.csrf()), map[string]string{"Origin": "null", "Sec-Fetch-Site": "same-origin"}); code != http.StatusSeeOther {
		t.Fatalf("browser form: %d", code)
	}
	anon := newOperatorBrowser(t)
	if code, _ := postFlag(anon, "free_hosted_h", form("x"), nil); code != http.StatusSeeOther {
		t.Fatalf("anonymous: %d", code)
	}
	if flagValue(t, "free_hosted_h") != "5" {
		t.Fatalf("value = %s", flagValue(t, "free_hosted_h"))
	}
}

// A failing audit insert (an operator that does not exist) rolls the value back with it.
func TestFlagChangeAndAuditAreOneTransaction(t *testing.T) {
	flagState(t, map[string]string{"free_hosted_h": "10"})
	pool := adminPool(t)
	ghost := admin.Operator{ID: "00000000-0000-0000-0000-000000000000", Login: "ghost"}
	err := admin.PGFlags{Pool: pool}.Set(context.Background(), ghost, "free_hosted_h", flags.Value{Kind: flags.KindInt, Int: 3}, "10", "x")
	if err == nil || errors.Is(err, admin.ErrFlagUnchanged) {
		t.Fatalf("err = %v", err)
	}
	if got := flagValue(t, "free_hosted_h"); got != "10" {
		t.Fatalf("value %s survived a failed audit insert", got)
	}
}

// dojo_admin may update value and updated_at only: not insert, delete or other columns.
func TestFlagGrantsAreNarrow(t *testing.T) {
	pool := adminPool(t)
	for _, q := range []string{
		"INSERT INTO system_flags (key, value) VALUES ('zz_new', 'true')",
		"DELETE FROM system_flags WHERE key = 'zz_none'",
		"UPDATE system_flags SET key = 'zz' WHERE key = 'zz_none'",
	} {
		if _, err := pool.Exec(context.Background(), q); err == nil {
			t.Errorf("dojo_admin ran %q", q)
		}
	}
}
