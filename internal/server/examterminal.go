package server

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kibanyadev/dojo/internal/server/repo"
)

const examTerminalPath = examsPath + "/current/terminal"

// terminal serves GET /v1/exams/current/terminal (design 3.13): 3.12's checks with the learner's current attempt in
// place of the active lab. Opening it starts the clock of a preparing attempt (R54).
func (e *Exams) terminal(w http.ResponseWriter, r *http.Request) {
	serveTerminal(w, r, termConfig{terminals: e.Terminals, origin: e.Origin, limit: e.termLimit}, e.findTerminal)
}

func (e *Exams) findTerminal(ctx context.Context, p principal) (termTarget, int, string) {
	t, err := e.Store.ExamTerminal(context.WithoutCancel(ctx), p.learner)
	switch {
	case errors.Is(err, repo.ErrExamTerminalNone):
		return termTarget{}, http.StatusNotFound, "not_found"
	case errors.Is(err, repo.ErrExamNotReady):
		return termTarget{}, http.StatusConflict, "exam_not_ready"
	case errors.Is(err, repo.ErrExamPaused):
		return termTarget{}, http.StatusConflict, "exam_paused"
	case err != nil:
		slog.Error("exam terminal failed", "error", err)
		return termTarget{}, http.StatusInternalServerError, "server_error"
	}
	return termTarget{runnerID: t.RunnerID, ended: func(ctx context.Context) string { return e.endedReason(ctx, p.learner, t.AttemptID) }}, 0, ""
}

// endedReason is the reason an open exam terminal closes with, else "": the attempt left running, or its machine is
// ending (the machine's own end_reason, as 3.12 maps it).
func (e *Exams) endedReason(ctx context.Context, learner, attempt pgtype.UUID) string {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), termEndedLookup)
	defer cancel()
	st, err := e.Store.ExamTerminalStatus(ctx, learner, attempt)
	if err != nil {
		return ""
	}
	return examEndReason(st)
}

func examEndReason(st repo.ExamTerminalStatus) string {
	switch {
	case !st.Found:
		return "ended"
	case st.AttemptState == "paused":
		return "paused"
	case st.AttemptState == "voided":
		return "voided"
	case st.AttemptState == "submitted", st.AttemptState == "grade_pending", st.AttemptState == "published", st.AttemptState == "appealed":
		return "submitted"
	case st.AttemptState != "running" && st.AttemptState != "preparing":
		return "ended"
	case (st.MachineState == "stopping" || st.MachineState == "destroyed" || st.MachineState == "failed") && st.EndReason != "":
		if r, ok := endReasons[st.EndReason]; ok {
			return r
		}
		return "ended"
	}
	return ""
}
