package admin

import (
	"context"
	"encoding/json"
	"errors"
	"html/template"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Audit actions of the A1 writes (design 3.14).
const (
	OverrideAction       = "exam.override"
	PublishAction        = "exam.publish"
	ResolveAction        = "appeal.resolve"
	voidedByOverturnNote = "Overturn of an earlier attempt"
	maxReviewNoteLen     = 1000
)

var itemCodeShape = regexp.MustCompile(`^[a-z][a-z0-9-]{0,23}$`)

var errBadForm = errors.New("the form the operator saw is missing or unreadable")

// notAllowed means the attempt matches the form but cannot take this action; Msg is safe to show.
type notAllowed struct{ Msg string }

func (e notAllowed) Error() string { return e.Msg }

type formItem struct {
	Passed   bool  `json:"passed"`
	Override *bool `json:"override"`
}

// reviewForm is the `expected` value of design R84: the attempt state and each item's effective result.
type reviewForm struct {
	State string              `json:"state"`
	Items map[string]formItem `json:"items"`
}

func parseForm(raw string) (reviewForm, error) {
	var f reviewForm
	if err := json.Unmarshal([]byte(raw), &f); err != nil || f.State == "" || f.Items == nil {
		return f, errBadForm
	}
	return f, nil
}

// ReviewActions are the A1 writes. Each runs one definer function and its audit rows in one transaction.
// ErrAttemptChanged means the form is stale and nothing was written.
type ReviewActions interface {
	// Override sets (passed true or false, note required) or clears (passed nil) an operator's decision on one item.
	Override(ctx context.Context, op Operator, attemptID, item string, passed *bool, note, expected string) error
	Publish(ctx context.Context, op Operator, attemptID, expected string) error
	// Resolve decides an appeal; an overturn voids later attempts, each with its own audit row.
	Resolve(ctx context.Context, op Operator, appealID, decision, note, expected string) error
}

func actionErr(err error) error {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return err
	}
	switch pgErr.Code {
	case serializationFailure:
		return ErrAttemptChanged
	case "23514":
		if pgErr.ConstraintName == "" { // raised by the function, written for the operator
			return notAllowed{pgErr.Message}
		}
	case "22023":
		return errBadForm
	}
	return err
}

// Override implements ReviewActions.
func (s PGReview) Override(ctx context.Context, op Operator, attemptID, item string, passed *bool, note, expected string) error {
	if !uuidShape.MatchString(attemptID) || !itemCodeShape.MatchString(item) {
		return ErrNotFound
	}
	f, err := parseForm(expected)
	if err != nil {
		return err
	}
	var notePtr *string
	if passed != nil {
		notePtr = &note
	}
	return WithAuditRows(ctx, s.Pool, op, func(tx pgx.Tx) ([]AuditEntry, error) {
		var ok bool
		err := tx.QueryRow(ctx, `SELECT override_item($1::uuid, $2, $3, $4, $5::uuid, $6::jsonb)`,
			attemptID, item, passed, notePtr, op.ID, expected).Scan(&ok)
		if err != nil {
			return nil, actionErr(err)
		}
		if !ok {
			return nil, notAllowed{"This attempt or item cannot take a decision now. Nothing was written."}
		}
		return []AuditEntry{overrideEntry(attemptID, item, passed, note, f)}, nil
	})
}

func overrideEntry(attemptID, item string, passed *bool, note string, f reviewForm) AuditEntry {
	var was any
	if o := f.Items[item].Override; o != nil {
		was = *o
	}
	var now any
	if passed != nil {
		now = *passed
	}
	e := AuditEntry{Action: OverrideAction, TargetType: "exam_attempt", TargetID: attemptID, Reason: note,
		Before: map[string]any{"passed": was}, After: map[string]any{"item": item, "passed": now}}
	if was == now {
		e.Before = nil
	}
	return e
}

// Publish implements ReviewActions.
func (s PGReview) Publish(ctx context.Context, op Operator, attemptID, expected string) error {
	if !uuidShape.MatchString(attemptID) {
		return ErrNotFound
	}
	f, err := parseForm(expected)
	if err != nil {
		return err
	}
	return WithAuditRows(ctx, s.Pool, op, func(tx pgx.Tx) ([]AuditEntry, error) {
		var result *string
		if err := tx.QueryRow(ctx, `SELECT admin_publish_attempt($1::uuid, $2::uuid, $3::jsonb)`, attemptID, op.ID, expected).Scan(&result); err != nil {
			return nil, actionErr(err)
		}
		if result == nil {
			return nil, notAllowed{"This attempt is not waiting for a review. Nothing was written."}
		}
		return []AuditEntry{{Action: PublishAction, TargetType: "exam_attempt", TargetID: attemptID,
			Before: map[string]any{"state": f.State}, After: map[string]any{"state": "published", "result": *result}}}, nil
	})
}

// Resolve implements ReviewActions.
func (s PGReview) Resolve(ctx context.Context, op Operator, appealID, decision, note, expected string) error {
	if !uuidShape.MatchString(appealID) {
		return ErrNotFound
	}
	if _, err := parseForm(expected); err != nil {
		return err
	}
	return WithAuditRows(ctx, s.Pool, op, func(tx pgx.Tx) ([]AuditEntry, error) {
		var raw []byte
		err := tx.QueryRow(ctx, `SELECT resolve_appeal($1::uuid, $2, $3, $4::uuid, $5::jsonb)`,
			appealID, decision, note, op.ID, expected).Scan(&raw)
		if err != nil {
			return nil, actionErr(err)
		}
		var out struct {
			Result string   `json:"result"`
			Voided []string `json:"voided"`
		}
		if raw == nil || json.Unmarshal(raw, &out) != nil {
			return nil, notAllowed{"This appeal is not open. Nothing was written."}
		}
		return resolveEntries(appealID, decision, note, out.Result, out.Voided), nil
	})
}

// resolveEntries is the appeal's own row plus one exam.void row per attempt the overturn voided.
func resolveEntries(appealID, decision, note, result string, voided []string) []AuditEntry {
	e := AuditEntry{Action: ResolveAction, TargetType: "exam_appeal", TargetID: appealID, Reason: note,
		Before: map[string]any{"state": "open"}, After: map[string]any{"state": decision}}
	if decision == "overturned" {
		e.Before["result"], e.After["result"] = "not_yet", result
	}
	entries := []AuditEntry{e}
	for _, id := range voided {
		entries = append(entries, AuditEntry{Action: VoidAction, TargetType: "exam_attempt", TargetID: id,
			Reason: voidedByOverturnNote, After: map[string]any{"state": "voided"}})
	}
	return entries
}

var noticePage = template.Must(template.New("notice").Parse(layoutTemplates + `{{template "head" .}}
<p class="back"><a href="{{.Back}}">{{.BackLabel}}</a></p>
<h1>{{.Heading}}</h1>
<p class="alert" role="alert">{{.Error}}</p>
{{template "foot" .}}`))

func (u *reviewUI) notice(w http.ResponseWriter, r *http.Request, code int, heading, msg, back, backLabel string) {
	render(w, code, noticePage, map[string]any{"Title": heading, "CSRF": csrfFrom(r.Context()),
		"Heading": heading, "Error": msg, "Back": back, "BackLabel": backLabel})
}

const staleMessage = "This attempt changed since you opened it. Nothing was written."

// fail answers an action error: stale, refused or broken. back is where the operator can look again.
func (u *reviewUI) fail(w http.ResponseWriter, r *http.Request, err error, back, backLabel string) {
	var na notAllowed
	switch {
	case errors.Is(err, ErrAttemptChanged):
		u.notice(w, r, http.StatusConflict, "Attempt changed", staleMessage, back, backLabel)
	case errors.As(err, &na):
		u.notice(w, r, http.StatusConflict, "Not allowed", na.Msg, back, backLabel)
	case errors.Is(err, errBadForm):
		u.notice(w, r, http.StatusBadRequest, "Form not readable", "Open the page again and resend. Nothing was written.", back, backLabel)
	case errors.Is(err, ErrNotFound):
		http.NotFound(w, r)
	default:
		slog.Error("review action failed", "route", r.Pattern, "error", oneLine(err))
		http.Error(w, "change failed", http.StatusInternalServerError)
	}
}

func noteOK(n string) bool {
	return n != "" && !strings.ContainsRune(n, 0) && utf8.RuneCountInString(n) <= maxReviewNoteLen
}

func (u *reviewUI) override(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), lookupTimeout)
	defer cancel()
	id := r.PathValue("id")
	back := "/review/attempts/" + url.PathEscape(id)
	if r.ParseForm() != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	note := strings.TrimSpace(r.PostForm.Get("note"))
	var passed *bool
	switch r.PostForm.Get("passed") {
	case "true", "false":
		v := r.PostForm.Get("passed") == "true"
		passed = &v
		if !noteOK(note) {
			u.notice(w, r, http.StatusBadRequest, "Note needed", "Write a note of 1 to 1,000 characters. Nothing was written.", back, "Back to the attempt")
			return
		}
	case "clear":
		note = ""
	default:
		u.notice(w, r, http.StatusBadRequest, "Decision needed", "Choose Passed, Not yet or Clear. Nothing was written.", back, "Back to the attempt")
		return
	}
	err := u.Review.Override(ctx, operatorFrom(r.Context()), id, r.PathValue("code"), passed, note, r.PostForm.Get("expected"))
	if err != nil {
		u.fail(w, r, err, back, "Open the attempt again")
		return
	}
	http.Redirect(w, r, back, http.StatusSeeOther)
}

func (u *reviewUI) publish(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), lookupTimeout)
	defer cancel()
	id := r.PathValue("id")
	back := "/review/attempts/" + url.PathEscape(id)
	if r.ParseForm() != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	if err := u.Review.Publish(ctx, operatorFrom(r.Context()), id, r.PostForm.Get("expected")); err != nil {
		u.fail(w, r, err, back, "Open the attempt again")
		return
	}
	http.Redirect(w, r, back, http.StatusSeeOther)
}

func (u *reviewUI) resolve(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), lookupTimeout)
	defer cancel()
	if r.ParseForm() != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	decision, note := r.PostForm.Get("decision"), strings.TrimSpace(r.PostForm.Get("note"))
	if decision != "upheld" && decision != "overturned" {
		u.notice(w, r, http.StatusBadRequest, "Decision needed", "Choose upheld or overturned. Nothing was written.", "/review", "Back to the queue")
		return
	}
	if !noteOK(note) {
		u.notice(w, r, http.StatusBadRequest, "Note needed", "Write a note of 1 to 1,000 characters. The learner reads it. Nothing was written.", "/review", "Back to the queue")
		return
	}
	if err := u.Review.Resolve(ctx, operatorFrom(r.Context()), r.PathValue("id"), decision, note, r.PostForm.Get("expected")); err != nil {
		u.fail(w, r, err, "/review", "Back to the queue")
		return
	}
	http.Redirect(w, r, "/review", http.StatusSeeOther)
}
