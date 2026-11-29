//go:build integration

package server_test

import (
	"encoding/json"
	"fmt"
	"testing"
)

type checksBody struct {
	Checks []struct {
		ItemID     string  `json:"item_id"`
		Title      *string `json:"title"`
		Result     string  `json:"result"`
		Passed     *int    `json:"passed"`
		Total      *int    `json:"total"`
		DurationMS int     `json:"duration_ms"`
		At         string  `json:"at"`
	} `json:"checks"`
}

func getChecks(t *testing.T, tok string) checksBody {
	t.Helper()
	code, body, h := getAs(t, tok, "/v1/checks")
	if code != 200 || h.Get("Cache-Control") != "no-store" {
		t.Fatalf("checks: %d %q %s", code, h.Get("Cache-Control"), body)
	}
	var b checksBody
	if err := json.Unmarshal([]byte(body), &b); err != nil || b.Checks == nil {
		t.Fatalf("decode %q: %v", body, err)
	}
	return b
}

// seedEvent writes one event straight into the table for a learner (by github id), at a server time.
func seedEvent(t *testing.T, githubID, typ, payload, at string) {
	t.Helper()
	asOwner(t, fmt.Sprintf("INSERT INTO events (org_id, learner_id, client_event_id, type, payload, at, client_at) "+
		"SELECT org_id, id, gen_random_uuid(), '%s', '%s'::jsonb, '%s', '%s' FROM learners WHERE github_id = %s", typ, payload, at, at, githubID))
}

func TestChecksReadIntegration(t *testing.T) {
	_, tok := eventsFixture(t) // ada (1001), ticket ev-role/one titled "T"
	asOwner(t, "INSERT INTO learners (org_id, github_id, github_login, username, email, age_confirmed_at, terms_accepted_at, terms_version) "+
		"SELECT id, 1002, 'bob', 'bob', 'bob@example.test', now(), now(), '2026-11-20' FROM orgs WHERE slug = 'public'")
	t.Cleanup(func() { asOwner(t, "DELETE FROM learners WHERE github_id = 1002") })

	if code, _, _ := getAs(t, "", "/v1/checks"); code != 401 {
		t.Fatalf("anonymous: %d", code)
	}
	if b := getChecks(t, tok); len(b.Checks) != 0 {
		t.Fatalf("empty: %+v", b)
	}

	// Other event types and another learner's checks are not listed.
	seedEvent(t, "1001", "ticket.started", `{"item_id":"ev-role/one","lab":"local"}`, "2026-12-01T09:00:00Z")
	seedEvent(t, "1001", "hint.opened", `{"item_id":"ev-role/one","hint":1}`, "2026-12-01T09:01:00Z")
	seedEvent(t, "1002", "check.run", `{"item_id":"ev-role/one","result":"pass","duration_ms":1}`, "2026-12-01T09:02:00Z")
	if b := getChecks(t, tok); len(b.Checks) != 0 {
		t.Fatalf("foreign or other types: %+v", b)
	}

	// passed and total null when absent, title null for an unknown item.
	seedEvent(t, "1001", "check.run", `{"item_id":"ev-role/one","result":"pass","duration_ms":65000}`, "2026-12-01T19:02:00Z")
	seedEvent(t, "1001", "check.run", `{"item_id":"ev-role/gone","result":"fail","passed":2,"total":3,"duration_ms":72000}`, "2026-12-02T10:41:00Z")
	b := getChecks(t, tok)
	if len(b.Checks) != 2 {
		t.Fatalf("two runs: %+v", b)
	}
	first, second := b.Checks[0], b.Checks[1]
	if first.ItemID != "ev-role/gone" || first.Title != nil || first.Result != "fail" || first.Passed == nil || *first.Passed != 2 ||
		first.Total == nil || *first.Total != 3 || first.DurationMS != 72000 || first.At != "2026-12-02T10:41:00Z" {
		t.Fatalf("first: %+v", first)
	}
	if second.ItemID != "ev-role/one" || second.Title == nil || *second.Title != "T" || second.Result != "pass" ||
		second.Passed != nil || second.Total != nil || second.At != "2026-12-01T19:02:00Z" {
		t.Fatalf("second: %+v", second)
	}

	// More than 10: only the 10 newest, newest first.
	for i := 0; i < 12; i++ {
		seedEvent(t, "1001", "check.run", fmt.Sprintf(`{"item_id":"ev-role/one","result":"pass","duration_ms":%d}`, i), fmt.Sprintf("2026-12-10T10:%02d:00Z", i))
	}
	b = getChecks(t, tok)
	if len(b.Checks) != 10 || b.Checks[0].DurationMS != 11 || b.Checks[9].DurationMS != 2 {
		t.Fatalf("ten newest: %d first=%d last=%d", len(b.Checks), b.Checks[0].DurationMS, b.Checks[9].DurationMS)
	}
}
