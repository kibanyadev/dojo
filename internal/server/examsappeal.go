package server

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/kibanyadev/dojo/internal/server/repo"
)

// maxAppealRequest bounds the JSON body of an appeal: the longest reason, escaped, plus its envelope.
const maxAppealRequest = 8 << 10

// maxAppealChars is the longest reason (R85).
const maxAppealChars = 1000

// validAppealReason reports whether a trimmed reason is 1 to 1,000 characters of text with no control character but
// a line break.
func validAppealReason(s string) bool {
	n := utf8.RuneCountInString(s)
	if n < 1 || n > maxAppealChars || !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) && r != '\n' && r != '\r' {
			return false
		}
	}
	return true
}

type examAppealView struct {
	State      string  `json:"state"`
	Reason     string  `json:"reason"`
	CreatedAt  *string `json:"created_at"`
	ResolvedAt *string `json:"resolved_at"`
	Note       *string `json:"note,omitempty"`
}

func examAppealObject(a *repo.ExamAppealView) *examAppealView {
	if a == nil {
		return nil
	}
	out := &examAppealView{State: a.State, Reason: a.Reason, CreatedAt: timePtr(a.CreatedAt), ResolvedAt: timePtr(a.ResolvedAt)}
	if a.ResolvedAt.Valid && a.Note != "" {
		out.Note = &a.Note
	}
	return out
}

// appeal serves POST /v1/exams/attempts/{id}/appeal: the learner's one appeal of a published Not yet (R85).
func (e *Exams) appeal(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	p, _ := principalOf(r.Context())
	id, ok := parseCanonicalUUID(r.PathValue("id"))
	if !ok {
		writeError(w, http.StatusNotFound, "not_found")
		return
	}
	var req struct {
		Reason *string `json:"reason"`
	}
	if !jsonBodyMax(w, r, &req, false, maxAppealRequest) || req.Reason == nil || !validAppealReason(strings.TrimSpace(*req.Reason)) {
		writeError(w, http.StatusBadRequest, "bad_request")
		return
	}
	err := e.Store.AppealExam(context.WithoutCancel(r.Context()), p.learner, id, strings.TrimSpace(*req.Reason))
	switch {
	case errors.Is(err, repo.ErrAppealNotFound):
		writeError(w, http.StatusNotFound, "not_found")
	case errors.Is(err, repo.ErrAppealClosed):
		writeError(w, http.StatusConflict, "appeal_closed")
	case errors.Is(err, repo.ErrAppealExists):
		writeError(w, http.StatusConflict, "appeal_exists")
	case err != nil:
		slog.Error("appeal exam failed", "route", r.Pattern, "error", err)
		writeError(w, http.StatusInternalServerError, "server_error")
	default:
		v, found, err := e.Store.CurrentExamAttempt(r.Context(), p.learner)
		if err != nil || !found {
			slog.Error("current exam attempt failed", "route", r.Pattern, "error", err)
			writeError(w, http.StatusInternalServerError, "server_error")
			return
		}
		writeJSON(w, http.StatusCreated, map[string]any{"attempt": e.object(r.Context(), v)})
	}
}

// appealUntil is when a Not yet with no appeal can still be appealed, or nil.
func appealUntil(v repo.ExamAttemptView, now time.Time) *string {
	if v.Row.State != "published" || v.Result == nil || v.Result.Result != "not_yet" || v.Appeal != nil || !v.Result.PublishedAt.Valid {
		return nil
	}
	until := v.Result.PublishedAt.Time.Add(appealWindow)
	if !now.Before(until) {
		return nil
	}
	s := until.UTC().Format(time.RFC3339)
	return &s
}
