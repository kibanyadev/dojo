package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kibanyadev/dojo/internal/server/repo"
)

func TestRecordName(t *testing.T) {
	tests := []struct {
		name, in, want, rule string
	}{
		{"plain", "Ada Lovelace", "Ada Lovelace", ""},
		{"trims unicode space", "\u00a0\u3000 Ada \u2003", "Ada", ""},
		{"normalizes to NFC", "Café", "Café", ""},
		{"40 characters", strings.Repeat("a", 40), strings.Repeat("a", 40), ""},
		{"40 characters, multibyte", strings.Repeat("é", 40), strings.Repeat("é", 40), ""},
		{"41 characters", strings.Repeat("a", 41), "", "too_long"},
		{"41 after NFC stays 41", strings.Repeat("é", 41), "", "too_long"},
		{"empty", "", "", "empty"},
		{"blank", " \t\u2003\u00a0", "", "empty"},
		{"trailing newline is trimmed", "Ada\n", "Ada", ""},
		{"newline inside", "Ada\nLovelace", "", "line_break"},
		{"carriage return", "Ada\rX", "", "line_break"},
		{"NEL", "Ada\u0085X", "", "line_break"},
		{"line separator", "Ada\u2028X", "", "line_break"},
		{"paragraph separator", "Ada\u2029X", "", "line_break"},
		{"NUL", "Ada\x00", "", "control_character"},
		{"tab inside", "Ada\tX", "", "control_character"},
		{"escape", "A\x1bX", "", "control_character"},
		{"C1 control", "A\u009bX", "", "control_character"},
		{"DEL", "A\x7fX", "", "control_character"},
		{"RLO", "Ada\u202eX", "", "control_character"},
		{"LRE", "\u202aAda", "", "control_character"},
		{"isolate", "Ada\u2066X", "", "control_character"},
		{"PDI", "Ada\u2069", "", "control_character"},
		{"zero width space", "Ada\u200bX", "", "control_character"},
		{"BOM", "\ufeffAda", "", "control_character"},
		{"word joiner", "Ada\u2060X", "", "control_character"},
		{"soft hyphen", "Ada\u00adX", "", "control_character"},
		{"ZWJ emoji", "\U0001F468\u200d\U0001F469\u200d\U0001F467", "\U0001F468\u200d\U0001F469\u200d\U0001F467", ""},
		{"ZWNJ", "\u0645\u06cc\u200c\u062e\u0648\u0627\u0647\u0645", "\u0645\u06cc\u200c\u062e\u0648\u0627\u0647\u0645", ""},
	}
	for _, tt := range tests {
		got, rule := recordName(tt.in)
		if got != tt.want || rule != tt.rule {
			t.Errorf("%s: got %q %q, want %q %q", tt.name, got, rule, tt.want, tt.rule)
		}
	}
}

type fakeRecord struct {
	facts    repo.RecordFacts
	byToken  map[string]pgtype.UUID // token hash as a string
	err      error
	hashes   [][]byte
	regen    []bool
	unshared int
	names    []*string
	shown    map[string]bool
	shownOK  bool
	shareNew bool
}

func (f *fakeRecord) RecordFacts(context.Context, pgtype.UUID) (repo.RecordFacts, error) {
	return f.facts, f.err
}

func (f *fakeRecord) RecordLearnerByToken(_ context.Context, h []byte) (pgtype.UUID, bool, error) {
	id, ok := f.byToken[string(h)]
	return id, ok, f.err
}

func (f *fakeRecord) ShareRecord(_ context.Context, _ pgtype.UUID, h []byte, regen bool) (bool, error) {
	f.hashes, f.regen = append(f.hashes, h), append(f.regen, regen)
	return f.shareNew || regen, f.err
}

func (f *fakeRecord) UnshareRecord(context.Context, pgtype.UUID) error { f.unshared++; return f.err }

func (f *fakeRecord) SetRecordName(_ context.Context, _ pgtype.UUID, n *string) error {
	f.names = append(f.names, n)
	return f.err
}

func (f *fakeRecord) SetRecordItemShown(_ context.Context, _ pgtype.UUID, ref string, shown bool) (bool, error) {
	if f.shown == nil {
		f.shown = map[string]bool{}
	}
	f.shown[ref] = shown
	return f.shownOK, f.err
}

func recordCall(t *testing.T, f *fakeRecord, c *fakeCatalog, method, target, body string, anon bool) *httptest.ResponseRecorder {
	t.Helper()
	return recordCallRL(t, NewRateLimits(1), f, c, method, target, body, anon)
}

func recordCallRL(t *testing.T, rl *RateLimits, f *fakeRecord, c *fakeCatalog, method, target, body string, anon bool) *httptest.ResponseRecorder {
	t.Helper()
	a := Auth{Store: &fakeSessions{row: activeRow(time.Now(), false)}, Catalog: c, Record: &Record{Store: f, Origin: "https://dojo.test"}}
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	if !anon {
		req.AddCookie(&http.Cookie{Name: SessionCookie, Value: goodToken})
	}
	if method != http.MethodGet {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(CSRFHeader, "1")
	}
	rec := httptest.NewRecorder()
	New(fakeReady{}, a, rl, nil, nil).ServeHTTP(rec, req)
	return rec
}

func recordFixture() (*fakeRecord, *fakeCatalog) {
	c := populatedCatalog()
	c.passes = []string{"support-l1"}
	c.progress = []repo.ListLearnerTicketStatesRow{{ItemID: "foundations/a", State: "passed"}, {ItemID: "foundations/b", State: "passed"}}
	name := "Ada"
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	return &fakeRecord{facts: repo.RecordFacts{Shared: true, Name: &name,
		Passes: map[string]time.Time{"support-l1": at},
		Items: []repo.PassedItem{
			{ID: "foundations/b", Title: "B", Role: "foundations", PassedAt: at.Add(-time.Hour), Shown: true},
			{ID: "foundations/a", Title: "A", Role: "foundations", PassedAt: at.Add(-2 * time.Hour)}}}}, c
}

func TestRecordPrivateView(t *testing.T) {
	f, c := recordFixture()
	rec := recordCall(t, f, c, http.MethodGet, "/v1/record", "", false)
	want := `{"shared":true,"name":"Ada","entries":[` +
		`{"kind":"role","ref":"foundations","title":"Foundations","passed_at":"2026-12-01T09:00:00Z","label":"practice"},` +
		`{"kind":"role","ref":"support-l1","title":"Support L1","passed_at":"2026-12-01T10:00:00Z","label":"verified"},` +
		`{"kind":"item","ref":"foundations/b","title":"B","passed_at":"2026-12-01T09:00:00Z","label":"practice","shown":true},` +
		`{"kind":"item","ref":"foundations/a","title":"A","passed_at":"2026-12-01T08:00:00Z","label":"practice","shown":false}]}`
	if rec.Code != 200 || strings.TrimSpace(rec.Body.String()) != want || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if rec := recordCall(t, f, c, http.MethodGet, "/v1/record", "", true); rec.Code != 401 {
		t.Fatalf("anonymous: %d", rec.Code)
	}
}

func TestRecordNameDefaultsToNull(t *testing.T) {
	f, c := recordFixture()
	f.facts.Name, f.facts.Shared = nil, false
	if rec := recordCall(t, f, c, http.MethodGet, "/v1/record", "", false); !strings.Contains(rec.Body.String(), `"shared":false,"name":null`) {
		t.Fatalf("%s", rec.Body)
	}
}

func shareToken(t *testing.T, f *fakeRecord) string {
	t.Helper()
	tok := "T" + strings.Repeat("a", 42)
	f.byToken = map[string]pgtype.UUID{string(HashToken(tok)): {Bytes: [16]byte{1}, Valid: true}}
	return tok
}

func TestPublicRecord(t *testing.T) {
	f, c := recordFixture()
	tok := shareToken(t, f)
	rec := recordCall(t, f, c, http.MethodGet, "/v1/records/"+tok, "", true)
	var got map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != 200 || got["name"] != "Ada" {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if _, ok := got["shared"]; ok {
		t.Fatalf("the public view carries shared: %s", rec.Body)
	}
	body := rec.Body.String()
	if strings.Contains(body, `"shown"`) || strings.Contains(body, "foundations/a") || !strings.Contains(body, "foundations/b") {
		t.Fatalf("only the shown items belong here: %s", body)
	}
	for k, v := range map[string]string{"Cache-Control": "no-store", "X-Robots-Tag": "noindex", "Referrer-Policy": "no-referrer"} {
		if rec.Header().Get(k) != v {
			t.Errorf("%s: %q", k, rec.Header().Get(k))
		}
	}
	f.facts.Name = nil
	if rec := recordCall(t, f, c, http.MethodGet, "/v1/records/"+tok, "", true); strings.Contains(rec.Body.String(), `"name"`) {
		t.Fatalf("no name set, yet: %s", rec.Body)
	}
}

func TestPublicRecordRoleDateIgnoresShown(t *testing.T) {
	const want = `"ref":"foundations","title":"Foundations","passed_at":"2026-12-01T09:00:00Z","label":"practice"`
	tests := []struct {
		name  string
		shown map[string]bool
		items []string
	}{
		{"none shown", map[string]bool{"foundations/a": false, "foundations/b": false}, nil},
		{"only the older shown", map[string]bool{"foundations/a": true, "foundations/b": false}, []string{"foundations/a"}},
		{"only the newer shown", map[string]bool{"foundations/a": false, "foundations/b": true}, []string{"foundations/b"}},
	}
	for _, tt := range tests {
		f, c := recordFixture()
		for i := range f.facts.Items {
			f.facts.Items[i].Shown = tt.shown[f.facts.Items[i].ID]
		}
		tok := shareToken(t, f)
		rec := recordCall(t, f, c, http.MethodGet, "/v1/records/"+tok, "", true)
		body := rec.Body.String()
		if rec.Code != 200 || !strings.Contains(body, want) || strings.Contains(body, "0001-01-01") {
			t.Errorf("%s: %d %s", tt.name, rec.Code, body)
		}
		if n := strings.Count(body, `"kind":"item"`); n != len(tt.items) {
			t.Errorf("%s: %d item entries, want %d: %s", tt.name, n, len(tt.items), body)
		}
		for _, id := range tt.items {
			if !strings.Contains(body, `"ref":"`+id+`"`) {
				t.Errorf("%s: %s missing: %s", tt.name, id, body)
			}
		}
		priv := recordCall(t, f, c, http.MethodGet, "/v1/record", "", false).Body.String()
		if !strings.Contains(priv, want) || strings.Count(priv, `"kind":"item"`) != 2 {
			t.Errorf("%s: private view changed: %s", tt.name, priv)
		}
	}
}

func TestPublicRecordMissesAreAlike(t *testing.T) {
	f, c := recordFixture()
	shareToken(t, f)
	for name, target := range map[string]string{"unknown": "/v1/records/" + strings.Repeat("b", 43), "short": "/v1/records/abc", "bad characters": "/v1/records/" + strings.Repeat("+", 43), "long": "/v1/records/" + strings.Repeat("a", 44)} {
		rec := recordCall(t, f, c, http.MethodGet, target, "", true)
		if rec.Code != 404 || strings.TrimSpace(rec.Body.String()) != `{"error":"not_found"}` {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
	tok := shareToken(t, f)
	f.facts.Shared = false
	if rec := recordCall(t, f, c, http.MethodGet, "/v1/records/"+tok, "", true); rec.Code != 404 {
		t.Errorf("unshared: %d", rec.Code)
	}
}

func TestPublicRecordIsLimitedPerIP(t *testing.T) {
	f, c := recordFixture()
	limited, rl := 0, NewRateLimits(1)
	for i := 0; i < recordsBurst+3; i++ {
		if recordCallRL(t, rl, f, c, http.MethodGet, "/v1/records/"+strings.Repeat("b", 43), "", true).Code == http.StatusTooManyRequests {
			limited++
		}
	}
	if limited != 3 {
		t.Fatalf("%d requests were limited, want 3", limited)
	}
}

func TestRecordShare(t *testing.T) {
	f, c := recordFixture()
	f.shareNew = true
	rec := recordCall(t, f, c, http.MethodPut, "/v1/record/share", `{"shared":true}`, false)
	var got struct {
		Shared bool   `json:"shared"`
		URL    string `json:"url"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	tok := strings.TrimPrefix(got.URL, "https://dojo.test/r/")
	if rec.Code != 200 || !got.Shared || len(tok) != 43 || !validToken(tok) || string(f.hashes[0]) != string(HashToken(tok)) || f.regen[0] {
		t.Fatalf("%d %s hashes=%d", rec.Code, rec.Body, len(f.hashes))
	}
	f.shareNew = false
	if rec := recordCall(t, f, c, http.MethodPut, "/v1/record/share", `{"shared":true}`, false); rec.Code != 200 || strings.Contains(rec.Body.String(), "url") {
		t.Fatalf("repeat: %d %s", rec.Code, rec.Body)
	}
	rec = recordCall(t, f, c, http.MethodPut, "/v1/record/share", `{"regenerate":true}`, false)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"url":"https://dojo.test/r/`) || !f.regen[len(f.regen)-1] {
		t.Fatalf("regenerate: %d %s", rec.Code, rec.Body)
	}
	if rec := recordCall(t, f, c, http.MethodPut, "/v1/record/share", `{"shared":false}`, false); rec.Code != 200 || strings.TrimSpace(rec.Body.String()) != `{"shared":false}` || f.unshared != 1 {
		t.Fatalf("off: %d %s", rec.Code, rec.Body)
	}
	for _, body := range []string{``, `{}`, `{"shared":true,"regenerate":true}`, `{"regenerate":false}`, `{"shared":"yes"}`, `{"x":1}`} {
		if rec := recordCall(t, f, c, http.MethodPut, "/v1/record/share", body, false); rec.Code != 400 {
			t.Errorf("%q: %d", body, rec.Code)
		}
	}
}

func TestRecordItems(t *testing.T) {
	f, c := recordFixture()
	f.shownOK = true
	rec := recordCall(t, f, c, http.MethodPut, "/v1/record/items/foundations/a", `{"shown":true}`, false)
	if rec.Code != 200 || strings.TrimSpace(rec.Body.String()) != `{"ref":"foundations/a","shown":true}` || !f.shown["foundations/a"] {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	f.shownOK = false
	if rec := recordCall(t, f, c, http.MethodPut, "/v1/record/items/foundations/zzz", `{"shown":true}`, false); rec.Code != 404 {
		t.Fatalf("not passed: %d", rec.Code)
	}
	if rec := recordCall(t, f, c, http.MethodPut, "/v1/record/items/Not%20An%20Id", `{"shown":true}`, false); rec.Code != 404 {
		t.Fatalf("bad ref: %d", rec.Code)
	}
	for _, body := range []string{``, `{}`, `{"shown":null}`, `{"shown":1}`} {
		if rec := recordCall(t, f, c, http.MethodPut, "/v1/record/items/foundations/a", body, false); rec.Code != 400 {
			t.Errorf("%q: %d", body, rec.Code)
		}
	}
}

func TestRecordNameRoute(t *testing.T) {
	f, c := recordFixture()
	rec := recordCall(t, f, c, http.MethodPut, "/v1/record/name", `{"name":"  Ada\u00a0"}`, false)
	if rec.Code != 200 || strings.TrimSpace(rec.Body.String()) != `{"name":"Ada"}` || *f.names[0] != "Ada" {
		t.Fatalf("set: %d %s", rec.Code, rec.Body)
	}
	for _, body := range []string{`{"name":null}`, `{"name":""}`, `{"name":"   "}`} {
		rec := recordCall(t, f, c, http.MethodPut, "/v1/record/name", body, false)
		if rec.Code != 200 || strings.TrimSpace(rec.Body.String()) != `{"name":null}` || f.names[len(f.names)-1] != nil {
			t.Errorf("%s: %d %s", body, rec.Code, rec.Body)
		}
	}
	stored := len(f.names)
	for body, rule := range map[string]string{
		`{"name":"` + strings.Repeat("a", 41) + `"}`: "too_long", `{"name":"a\u0000b"}`: "control_character",
		`{"name":"a\u202eb"}`: "control_character", `{"name":"a\nb"}`: "line_break", `{"name":"a\u2028b"}`: "line_break"} {
		rec := recordCall(t, f, c, http.MethodPut, "/v1/record/name", body, false)
		if rec.Code != 400 || !strings.Contains(rec.Body.String(), `"error":"invalid_name"`) || !strings.Contains(rec.Body.String(), `"rule":"`+rule+`"`) {
			t.Errorf("%s: %d %s", body, rec.Code, rec.Body)
		}
	}
	for _, body := range []string{``, `{}`, `{"name":5}`, `{"name":"a","x":1}`} {
		if rec := recordCall(t, f, c, http.MethodPut, "/v1/record/name", body, false); rec.Code != 400 || strings.Contains(rec.Body.String(), "invalid_name") {
			t.Errorf("%q: %d %s", body, rec.Code, rec.Body)
		}
	}
	if len(f.names) != stored {
		t.Fatalf("a refused name was stored")
	}
}

// R64: the raw token never reaches a log, on a hit, a miss or a failing read.
func TestPublicRecordNeverLogsTheToken(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })
	f, c := recordFixture()
	tok := shareToken(t, f)
	miss := strings.Repeat("m", 43)
	recordCall(t, f, c, http.MethodGet, "/v1/records/"+tok, "", true)
	recordCall(t, f, c, http.MethodGet, "/v1/records/"+miss, "", true)
	f.err = errors.New("database down")
	if rec := recordCall(t, f, c, http.MethodGet, "/v1/records/"+tok, "", true); rec.Code != 500 {
		t.Fatalf("failing read: %d", rec.Code)
	}
	if !strings.Contains(buf.String(), "record failed") {
		t.Fatalf("the failure was not logged: %q", buf.String())
	}
	for _, secret := range []string{tok, miss, "/v1/records/" + tok} {
		if strings.Contains(buf.String(), secret) {
			t.Fatalf("the log holds the token: %s", buf.String())
		}
	}
}
