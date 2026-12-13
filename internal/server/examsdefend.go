package server

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kibanyadev/dojo/internal/exam/limits"
	"github.com/kibanyadev/dojo/internal/server/repo"
)

// maxDefendRequest bounds the JSON body of a defend save: the longest answer, escaped, plus its envelope.
const maxDefendRequest = 32 << 10

type examDefendView struct {
	Questions []string `json:"questions"`
	Answers   []string `json:"answers"`
	ClosesAt  string   `json:"closes_at"`
	Closed    bool     `json:"closed"`
}

// examDefendObject is the attempt object's defend block: {"preparing": true} until the questions exist (R81).
func examDefendObject(d *repo.ExamDefend) any {
	if d.Preparing {
		return map[string]bool{"preparing": true}
	}
	return examDefendView{Questions: d.Questions, Answers: d.Answers, ClosesAt: d.ClosesAt.UTC().Format(time.RFC3339), Closed: d.Closed}
}

func validDefendAnswer(s string) bool {
	return len(s) <= limits.MaxDefendBytes && utf8.ValidString(s) && !strings.ContainsRune(s, 0) && utf8.RuneCountInString(s) <= limits.MaxDefendChars
}

// saveDefend serves PUT /v1/exams/current/defend/{n}: the draft of one defend answer. It changes no state, so it sends
// no event.
func (e *Exams) saveDefend(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	p, _ := principalOf(r.Context())
	v := r.PathValue("n")
	if len(v) != 1 || v[0] < '1' || v[0] > '3' {
		writeError(w, http.StatusNotFound, "not_found")
		return
	}
	n := int(v[0] - '0')
	var req struct {
		Answer *string `json:"answer"`
	}
	if !jsonBodyMax(w, r, &req, false, maxDefendRequest) || req.Answer == nil || !validDefendAnswer(*req.Answer) {
		writeError(w, http.StatusBadRequest, "bad_request")
		return
	}
	saved, err := e.Store.SaveExamDefend(context.WithoutCancel(r.Context()), p.learner, n, *req.Answer)
	switch {
	case errors.Is(err, repo.ErrExamDefendClosed):
		writeError(w, http.StatusConflict, "defend_closed")
	case errors.Is(err, repo.ErrLearnerGone):
		writeError(w, http.StatusUnauthorized, "unauthenticated")
	case err != nil:
		slog.Error("save exam defend failed", "route", r.Pattern, "error", err)
		writeError(w, http.StatusInternalServerError, "server_error")
	default:
		writeJSON(w, http.StatusOK, map[string]any{"saved_at": saved.UTC().Format(time.RFC3339Nano)})
	}
}

// closeDefend serves POST /v1/exams/current/defend/close: the learner sends the answers or skips.
func (e *Exams) closeDefend(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	p, _ := principalOf(r.Context())
	var req struct {
		Skipped *bool `json:"skipped"`
	}
	if !jsonBody(w, r, &req, false) || req.Skipped == nil {
		writeError(w, http.StatusBadRequest, "bad_request")
		return
	}
	err := e.Store.CloseExamDefendByLearner(context.WithoutCancel(r.Context()), p.learner, *req.Skipped)
	switch {
	case errors.Is(err, repo.ErrExamDefendClosed):
		writeError(w, http.StatusConflict, "defend_closed")
	case errors.Is(err, repo.ErrLearnerGone):
		writeError(w, http.StatusUnauthorized, "unauthenticated")
	case err != nil:
		slog.Error("close exam defend failed", "route", r.Pattern, "error", err)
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
