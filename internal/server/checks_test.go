package server

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kibanyadev/dojo/internal/server/repo"
)

func checkRow(payload, title, at string) repo.ListLearnerCheckRunsRow {
	tm, _ := time.Parse(time.RFC3339, at)
	r := repo.ListLearnerCheckRunsRow{Payload: []byte(payload), At: pgtype.Timestamptz{Time: tm, Valid: true}}
	if title != "" {
		r.Title = pgtype.Text{String: title, Valid: true}
	}
	return r
}

func TestChecksFields(t *testing.T) {
	f := populatedCatalog()
	f.checks = []repo.ListLearnerCheckRunsRow{
		checkRow(`{"item_id":"support-l1/perms-03","result":"fail","passed":2,"total":3,"duration_ms":72000}`, "Fix the shared folder", "2026-12-02T10:41:00Z"),
		checkRow(`{"item_id":"support-l1/sudo-01","result":"pass","duration_ms":65000}`, "Give Ada sudo", "2026-12-01T19:02:00Z"),
		checkRow(`{"item_id":"gone/item","result":"pass","passed":0,"total":0,"duration_ms":5}`, "", "2026-11-30T08:00:00Z"),
	}
	rec := getCatalogRoute(t, f, "/v1/checks", false, false)
	want := `{"checks":[{"item_id":"support-l1/perms-03","title":"Fix the shared folder","result":"fail","passed":2,"total":3,"duration_ms":72000,"at":"2026-12-02T10:41:00Z"},` +
		`{"item_id":"support-l1/sudo-01","title":"Give Ada sudo","result":"pass","passed":null,"total":null,"duration_ms":65000,"at":"2026-12-01T19:02:00Z"},` +
		`{"item_id":"gone/item","title":null,"result":"pass","passed":0,"total":0,"duration_ms":5,"at":"2026-11-30T08:00:00Z"}]}` + "\n"
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" || rec.Body.String() != want {
		t.Fatalf("%d %q\ngot  %s\nwant %s", rec.Code, rec.Header().Get("Cache-Control"), rec.Body, want)
	}
}

func TestChecksEmpty(t *testing.T) {
	rec := getCatalogRoute(t, populatedCatalog(), "/v1/checks", false, false)
	if rec.Code != http.StatusOK || rec.Body.String() != "{\"checks\":[]}\n" {
		t.Fatalf("%d %q", rec.Code, rec.Body)
	}
}

func TestChecksReadFailure(t *testing.T) {
	f := populatedCatalog()
	f.err = errors.New("db down")
	if rec := getCatalogRoute(t, f, "/v1/checks", false, false); rec.Code != http.StatusInternalServerError {
		t.Fatalf("%d", rec.Code)
	}
}

func TestChecksBadPayload(t *testing.T) {
	f := populatedCatalog()
	f.checks = []repo.ListLearnerCheckRunsRow{checkRow(`[]`, "", "2026-12-01T19:02:00Z")}
	if rec := getCatalogRoute(t, f, "/v1/checks", false, false); rec.Code != http.StatusInternalServerError {
		t.Fatalf("%d", rec.Code)
	}
}

func TestChecksIsALearnerRead(t *testing.T) {
	if !isLearnerRead("GET /v1/checks") {
		t.Fatal("GET /v1/checks must take the read budget")
	}
}
