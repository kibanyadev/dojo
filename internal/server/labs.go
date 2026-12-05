package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kibanyadev/dojo/internal/server/repo"
	"github.com/kibanyadev/dojo/internal/sshkey"
)

const (
	labsPath    = "/v1/labs"
	maxLabsBody = 32 << 10
)

// LabStarter admits hosted labs.
type LabStarter interface {
	StartLab(ctx context.Context, p repo.StartLabParams) (repo.StartLabResult, error)
}

// LabReader reads a learner's current lab.
type LabReader interface {
	CurrentLab(ctx context.Context, learner pgtype.UUID) (repo.GetLabViewRow, bool, error)
}

// LabCanceler ends a learner's own hosted lab.
type LabCanceler interface {
	CancelLab(ctx context.Context, learner pgtype.UUID) (repo.CancelLabResult, error)
}

// Labs serves the hosted lab routes (design 3.11). Open reports hosted_labs_open.
type Labs struct {
	Starter  LabStarter
	Reader   LabReader
	Canceler LabCanceler
	Open     func(context.Context) bool
	Gateway  *Gateway // nil leaves the ssh block out
	// Terminals and Origin (PUBLIC_ORIGIN without a trailing slash) back GET /v1/labs/current/terminal; nil Terminals answers 404.
	Terminals TerminalDialer
	Origin    string
	termLimit Limiter // set by New from RateLimits.Terminal
}

// object draws a lab row with the gateway block when the lab is reachable.
func (l *Labs) object(ctx context.Context, row repo.GetLabViewRow) labView {
	var gw *labSSH
	if l.Gateway != nil && (row.State == "ready" || row.State == "running") {
		if key := l.Gateway.HostKey(ctx); key != "" {
			gw = &labSSH{Host: l.Gateway.Host, Port: l.Gateway.Port, HostKey: key}
		}
	}
	return labObject(row, gw)
}

type labRequest struct {
	ItemID       *string `json:"item_id"`
	SSHPublicKey *string `json:"ssh_public_key"`
}

// start serves POST /v1/labs. The route never calls the runner: it only writes the row the worker later drives.
func (l *Labs) start(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	p, _ := principalOf(r.Context())
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		writeError(w, http.StatusBadRequest, "bad_request")
		return
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxLabsBody))
	dec.DisallowUnknownFields()
	var req labRequest
	if err := dec.Decode(&req); err != nil || dec.Decode(&struct{}{}) != io.EOF || req.ItemID == nil || *req.ItemID == "" ||
		(req.SSHPublicKey != nil && !p.bearer) {
		writeError(w, http.StatusBadRequest, "bad_request")
		return
	}
	if l.Open == nil || !l.Open(r.Context()) {
		writeError(w, http.StatusForbidden, "hosted_closed")
		return
	}
	in := repo.StartLabParams{LearnerID: p.learner, ItemID: *req.ItemID}
	if req.SSHPublicKey != nil {
		key, err := sshkey.Parse(*req.SSHPublicKey)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_key")
			return
		}
		in.Key, in.CLIToken = key, p.cliToken
	}
	res, err := l.Starter.StartLab(context.WithoutCancel(r.Context()), in)
	var open *repo.LabOpenError
	var used *repo.HoursUsedError
	switch {
	case errors.As(err, &used):
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "hours_used", "resets_at": used.ResetsAt})
	case errors.Is(err, repo.ErrFairUse):
		writeError(w, http.StatusForbidden, "fair_use_reached")
	case errors.As(err, &open):
		writeJSON(w, http.StatusConflict, map[string]string{"error": "lab_open", "item_id": open.ItemID})
	case errors.Is(err, repo.ErrExamOpen):
		writeError(w, http.StatusConflict, "exam_open")
	case errors.Is(err, repo.ErrUnknownItem):
		writeError(w, http.StatusNotFound, "not_found")
	case errors.Is(err, repo.ErrLearnerGone):
		writeError(w, http.StatusUnauthorized, "unauthenticated")
	case err != nil:
		slog.Error("start lab failed", "route", r.Pattern, "error", err)
		writeError(w, http.StatusInternalServerError, "server_error")
	case res.Created:
		writeJSON(w, http.StatusAccepted, map[string]any{"lab": l.object(r.Context(), res.Lab)})
	default:
		writeJSON(w, http.StatusOK, map[string]any{"lab": l.object(r.Context(), res.Lab)})
	}
}

// current serves GET /v1/labs/current: the caller's own lab or null. The learner comes from the session, never the URL.
func (l *Labs) current(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	p, _ := principalOf(r.Context())
	row, found, err := l.Reader.CurrentLab(r.Context(), p.learner)
	switch {
	case err != nil:
		slog.Error("current lab failed", "route", r.Pattern, "error", err)
		writeError(w, http.StatusInternalServerError, "server_error")
	case !found:
		writeJSON(w, http.StatusOK, map[string]any{"lab": nil})
	default:
		writeJSON(w, http.StatusOK, map[string]any{"lab": l.object(r.Context(), row)})
	}
}

// cancel serves DELETE /v1/labs/current: 202 with the lab on its way out, 204 when nothing is active. The
// learner comes from the session, never the URL, so a learner can only end their own lab.
func (l *Labs) cancel(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	p, _ := principalOf(r.Context())
	res, err := l.Canceler.CancelLab(context.WithoutCancel(r.Context()), p.learner)
	switch {
	case err != nil:
		slog.Error("cancel lab failed", "route", r.Pattern, "error", err)
		writeError(w, http.StatusInternalServerError, "server_error")
	case !res.Found:
		w.WriteHeader(http.StatusNoContent)
	default:
		writeJSON(w, http.StatusAccepted, map[string]any{"lab": l.object(r.Context(), res.Lab)})
	}
}
