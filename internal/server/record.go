package server

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgtype"
	"golang.org/x/text/unicode/norm"

	"github.com/kibanyadev/dojo/internal/server/repo"
)

const (
	recordPath    = "/v1/record"
	recordsPath   = "/v1/records/{token}"
	maxRecordName = 40
)

var itemRefPattern = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*(/[a-z0-9]+(-[a-z0-9]+)*)*$`)

// RecordStore is what the record routes read and write (design 3.13, R63, R64, R69).
type RecordStore interface {
	RecordFacts(ctx context.Context, learner pgtype.UUID) (repo.RecordFacts, error)
	RecordLearnerByToken(ctx context.Context, hash []byte) (pgtype.UUID, bool, error)
	ShareRecord(ctx context.Context, learner pgtype.UUID, hash []byte, regenerate bool) (bool, error)
	UnshareRecord(ctx context.Context, learner pgtype.UUID) error
	SetRecordName(ctx context.Context, learner pgtype.UUID, name *string) error
	SetRecordItemShown(ctx context.Context, learner pgtype.UUID, ref string, shown bool) (bool, error)
}

// Record serves the track record routes. Origin is PUBLIC_ORIGIN, the base of the share link.
type Record struct {
	Store  RecordStore
	Origin string
}

type recordEntry struct {
	Kind     string `json:"kind"`
	Ref      string `json:"ref"`
	Title    string `json:"title"`
	PassedAt string `json:"passed_at"`
	Label    string `json:"label"`
	Shown    *bool  `json:"shown,omitempty"`
}

type recordView struct {
	Shared  bool          `json:"shared"`
	Name    *string       `json:"name"`
	Entries []recordEntry `json:"entries"`
}

type publicRecordView struct {
	Name    *string       `json:"name,omitempty"`
	Entries []recordEntry `json:"entries"`
}

// recordEntries derives the record (R63): the passed roles of the learner's path in path order, then the
// passed items newest first. Only a role_passes row reads "verified".
func (a Auth) recordEntries(ctx context.Context, learner pgtype.UUID, f repo.RecordFacts, private bool) ([]recordEntry, error) {
	path, _, err := a.loadPathFor(ctx, learner)
	if err != nil {
		return nil, err
	}
	out := []recordEntry{}
	for _, role := range path.Roles {
		if !role.Passed {
			continue
		}
		e := recordEntry{Kind: "role", Ref: role.Slug, Title: role.Title, Label: "practice"}
		var at time.Time
		if t, ok := f.Passes[role.Slug]; ok {
			e.Label, at = "verified", t
		} else {
			// The date comes from every passed item, shown or not, so what the learner shows never moves it.
			for _, it := range f.Items {
				if it.Role == role.Slug && it.PassedAt.After(at) {
					at = it.PassedAt
				}
			}
		}
		if at.IsZero() {
			continue
		}
		e.PassedAt = at.UTC().Format(time.RFC3339)
		out = append(out, e)
	}
	for _, it := range f.Items {
		if !private && !it.Shown {
			continue
		}
		e := recordEntry{Kind: "item", Ref: it.ID, Title: it.Title, PassedAt: it.PassedAt.UTC().Format(time.RFC3339), Label: "practice"}
		if private {
			shown := it.Shown
			e.Shown = &shown
		}
		out = append(out, e)
	}
	return out, nil
}

func recordFailed(w http.ResponseWriter, r *http.Request, err error) {
	if r.Context().Err() != nil {
		return
	}
	if errors.Is(err, repo.ErrLearnerGone) {
		writeError(w, http.StatusUnauthorized, "unauthenticated")
		return
	}
	slog.Error("record failed", "route", r.Pattern, "error", err)
	writeError(w, http.StatusInternalServerError, "server_error")
}

// record serves GET /v1/record: everything the learner passed, with each item's shown flag.
func (a Auth) record(w http.ResponseWriter, r *http.Request) {
	learner := principalLearner(r)
	f, err := a.Record.Store.RecordFacts(r.Context(), learner)
	if err != nil {
		recordFailed(w, r, err)
		return
	}
	entries, err := a.recordEntries(r.Context(), learner, f, true)
	if err != nil {
		recordFailed(w, r, err)
		return
	}
	writeNoStore(w, recordView{Shared: f.Shared, Name: f.Name, Entries: entries})
}

// validToken is the shape of a share token: 43 base64url characters. Anything else is a miss without a query.
func validToken(s string) bool {
	if len(s) != tokenLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '-' && c != '_' {
			return false
		}
	}
	return true
}

// publicRecord serves GET /v1/records/{token}: no credential, one 404 for every miss (R64). Nothing of the
// request reaches a log; failures name the route pattern only.
func (a Auth) publicRecord(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Robots-Tag", "noindex")
	token := r.PathValue("token")
	if !validToken(token) {
		writeError(w, http.StatusNotFound, "not_found")
		return
	}
	learner, ok, err := a.Record.Store.RecordLearnerByToken(r.Context(), HashToken(token))
	if err != nil {
		recordFailed(w, r, err)
		return
	}
	if !ok {
		writeError(w, http.StatusNotFound, "not_found")
		return
	}
	f, err := a.Record.Store.RecordFacts(r.Context(), learner)
	if err == nil && !f.Shared {
		err = repo.ErrLearnerGone
	}
	var entries []recordEntry
	if err == nil {
		entries, err = a.recordEntries(r.Context(), learner, f, false)
	}
	if errors.Is(err, repo.ErrLearnerGone) {
		writeError(w, http.StatusNotFound, "not_found")
		return
	}
	if err != nil {
		recordFailed(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, publicRecordView{Name: f.Name, Entries: entries})
}

// putShare serves PUT /v1/record/share: {"shared": true}, {"regenerate": true} or {"shared": false}. The token
// is shown once; a repeat {"shared": true} keeps the link and shows no URL.
func (a Auth) putShare(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var req struct {
		Shared     *bool `json:"shared"`
		Regenerate *bool `json:"regenerate"`
	}
	if !jsonBody(w, r, &req, false) || (req.Shared == nil) == (req.Regenerate == nil) || (req.Regenerate != nil && !*req.Regenerate) {
		writeError(w, http.StatusBadRequest, "bad_request")
		return
	}
	ctx, learner, st := context.WithoutCancel(r.Context()), principalLearner(r), a.Record.Store
	if req.Shared != nil && !*req.Shared {
		if err := st.UnshareRecord(ctx, learner); err != nil {
			recordFailed(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"shared": false})
		return
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		recordFailed(w, r, err)
		return
	}
	token := base64.RawURLEncoding.EncodeToString(raw)
	applied, err := st.ShareRecord(ctx, learner, HashToken(token), req.Regenerate != nil)
	switch {
	case err != nil:
		recordFailed(w, r, err)
	case !applied:
		writeJSON(w, http.StatusOK, map[string]any{"shared": true})
	default:
		writeJSON(w, http.StatusOK, map[string]any{"shared": true, "url": a.Record.Origin + "/r/" + token})
	}
}

// putItem serves PUT /v1/record/items/{ref...}: show or hide one passed item.
func (a Auth) putItem(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	ref := r.PathValue("ref")
	if len(ref) > 64 || !itemRefPattern.MatchString(ref) {
		writeError(w, http.StatusNotFound, "not_found")
		return
	}
	var req struct {
		Shown *bool `json:"shown"`
	}
	if !jsonBody(w, r, &req, false) || req.Shown == nil {
		writeError(w, http.StatusBadRequest, "bad_request")
		return
	}
	ok, err := a.Record.Store.SetRecordItemShown(context.WithoutCancel(r.Context()), principalLearner(r), ref, *req.Shown)
	switch {
	case err != nil:
		recordFailed(w, r, err)
	case !ok:
		writeError(w, http.StatusNotFound, "not_found")
	default:
		writeJSON(w, http.StatusOK, map[string]any{"ref": ref, "shown": *req.Shown})
	}
}

// recordName normalizes and checks the display name (R69): NFC, Unicode-trimmed, 1 to 40 characters, no control
// character, format character (Cf, which includes the bidirectional controls; ZWNJ and ZWJ stay) or line separator. A rule it broke comes back as its name; "empty" means the
// name is blank, which the caller treats as a clear.
func recordName(s string) (name, rule string) {
	s = strings.TrimFunc(norm.NFC.String(s), unicode.IsSpace)
	if s == "" {
		return "", "empty"
	}
	for _, c := range s {
		switch {
		case c == '\n' || c == '\r' || c == 0x85 || c == 0x2028 || c == 0x2029:
			return "", "line_break"
		case unicode.IsControl(c) || unicode.Is(unicode.Cf, c) && c != 0x200C && c != 0x200D:
			return "", "control_character"
		}
	}
	if utf8.RuneCountInString(s) > maxRecordName {
		return "", "too_long"
	}
	return s, ""
}

// putName serves PUT /v1/record/name: {"name": "..."} sets it, null or a blank string clears it.
func (a Auth) putName(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var req struct {
		Name json.RawMessage `json:"name"`
	}
	if !jsonBody(w, r, &req, false) || req.Name == nil {
		writeError(w, http.StatusBadRequest, "bad_request")
		return
	}
	var name *string
	if string(req.Name) != "null" {
		var raw string
		if err := json.Unmarshal(req.Name, &raw); err != nil {
			writeError(w, http.StatusBadRequest, "bad_request")
			return
		}
		n, rule := recordName(raw)
		switch rule {
		case "":
			name = &n
		case "empty":
		default:
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_name", "rule": rule})
			return
		}
	}
	if err := a.Record.Store.SetRecordName(context.WithoutCancel(r.Context()), principalLearner(r), name); err != nil {
		recordFailed(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"name": name})
}
