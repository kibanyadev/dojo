package server

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kibanyadev/dojo/internal/exam/limits"
	"github.com/kibanyadev/dojo/internal/server/repo"
)

// maxAnswerRequest bounds the JSON body of a save: the longest answer, escaped, plus its envelope.
const maxAnswerRequest = 256 << 10

var itemCodePattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,23}$`)

type examItem struct {
	Code    string  `json:"code"`
	Kind    string  `json:"kind"`
	Title   string  `json:"title"`
	Body    *string `json:"body,omitempty"`
	SavedAt *string `json:"saved_at,omitempty"`
}

type examPart struct {
	Code  string          `json:"code"`
	Title string          `json:"title"`
	From  json.RawMessage `json:"from"`
	Body  string          `json:"body"`
	Items []examItem      `json:"items"`
}

// examParts draws the parts of a running attempt from its snapshot, each with its items and the answers saved so far
// (design 3.13). A snapshot that does not decode draws none.
func examParts(w *repo.ExamWork) []examPart {
	var parts []struct{ Code, Title string }
	var items []struct{ Code, Kind, Part, Title string }
	var messages map[string]struct {
		From json.RawMessage `json:"from"`
		Body string          `json:"body"`
	}
	if json.Unmarshal(w.Parts, &parts) != nil || json.Unmarshal(w.Items, &items) != nil || json.Unmarshal(w.Messages, &messages) != nil {
		return nil
	}
	out := make([]examPart, 0, len(parts))
	for _, p := range parts {
		m := messages[p.Code]
		part := examPart{Code: p.Code, Title: p.Title, From: m.From, Body: m.Body, Items: []examItem{}}
		if part.From == nil {
			part.From = json.RawMessage("null")
		}
		for _, it := range items {
			if it.Part != p.Code {
				continue
			}
			item := examItem{Code: it.Code, Kind: it.Kind, Title: it.Title}
			if it.Kind == "rubric" {
				a := w.Answers[it.Code]
				item.Body = &a.Body
				if !a.SavedAt.IsZero() {
					at := a.SavedAt.UTC().Format(time.RFC3339)
					item.SavedAt = &at
				}
			}
			part.Items = append(part.Items, item)
		}
		out = append(out, part)
	}
	return out
}

// validAnswer reports whether body fits an answer box: valid UTF-8 without NUL, within the character and byte bounds.
func validAnswer(body string) bool {
	return len(body) <= limits.MaxAnswerBytes && utf8.ValidString(body) && !strings.ContainsRune(body, 0) &&
		utf8.RuneCountInString(body) <= limits.MaxAnswerChars
}

// saveAnswer serves PUT /v1/exams/current/answers/{item}: the autosave of one answer box (R57).
func (e *Exams) saveAnswer(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	p, _ := principalOf(r.Context())
	item := r.PathValue("item")
	if !itemCodePattern.MatchString(item) {
		writeError(w, http.StatusNotFound, "not_found")
		return
	}
	var req struct {
		Body *string `json:"body"`
	}
	if !jsonBodyMax(w, r, &req, false, maxAnswerRequest) || req.Body == nil || !validAnswer(*req.Body) {
		writeError(w, http.StatusBadRequest, "bad_request")
		return
	}
	saved, err := e.Store.SaveExamAnswer(context.WithoutCancel(r.Context()), p.learner, item, *req.Body)
	switch {
	case errors.Is(err, repo.ErrExamItemNotFound):
		writeError(w, http.StatusNotFound, "not_found")
	case errors.Is(err, repo.ErrExamNotRunning):
		writeError(w, http.StatusConflict, "exam_not_running")
	case errors.Is(err, repo.ErrLearnerGone):
		writeError(w, http.StatusUnauthorized, "unauthenticated")
	case err != nil:
		slog.Error("save exam answer failed", "route", r.Pattern, "error", err)
		writeError(w, http.StatusInternalServerError, "server_error")
	default:
		writeJSON(w, http.StatusOK, map[string]any{"saved_at": saved.UTC().Format(time.RFC3339Nano)})
	}
}

// submit serves POST /v1/exams/current/submit: the learner hands in the work day. A lost machine ends the attempt as
// lost instead (R68).
func (e *Exams) submit(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	p, _ := principalOf(r.Context())
	var req struct {
		Confirm bool `json:"confirm"`
	}
	if !jsonBody(w, r, &req, false) || !req.Confirm {
		writeError(w, http.StatusBadRequest, "bad_request")
		return
	}
	err := e.Store.SubmitExam(context.WithoutCancel(r.Context()), p.learner)
	switch {
	case errors.Is(err, repo.ErrExamMachineLost):
		writeError(w, http.StatusConflict, "exam_machine_lost")
	case errors.Is(err, repo.ErrExamNotRunning):
		writeError(w, http.StatusConflict, "exam_not_running")
	case errors.Is(err, repo.ErrLearnerGone):
		writeError(w, http.StatusUnauthorized, "unauthenticated")
	case err != nil:
		slog.Error("submit exam failed", "route", r.Pattern, "error", err)
		writeError(w, http.StatusInternalServerError, "server_error")
	default:
		v, found, err := e.Store.CurrentExamAttempt(r.Context(), p.learner)
		if err != nil || !found {
			slog.Error("current exam attempt failed", "route", r.Pattern, "error", err)
			writeError(w, http.StatusInternalServerError, "server_error")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"attempt": e.object(r.Context(), v)})
	}
}
