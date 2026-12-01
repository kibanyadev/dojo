package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"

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

// Labs serves the hosted lab routes (design 3.11). Open reports hosted_labs_open.
type Labs struct {
	Starter LabStarter
	Open    func(context.Context) bool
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
	switch {
	case errors.As(err, &open):
		writeJSON(w, http.StatusConflict, map[string]string{"error": "lab_open", "item_id": open.ItemID})
	case errors.Is(err, repo.ErrUnknownItem):
		writeError(w, http.StatusNotFound, "not_found")
	case errors.Is(err, repo.ErrLearnerGone):
		writeError(w, http.StatusUnauthorized, "unauthenticated")
	case err != nil:
		slog.Error("start lab failed", "route", r.Pattern, "error", err)
		writeError(w, http.StatusInternalServerError, "server_error")
	case res.Created:
		writeJSON(w, http.StatusAccepted, map[string]any{"lab": labObject(res.Lab)})
	default:
		writeJSON(w, http.StatusOK, map[string]any{"lab": labObject(res.Lab)})
	}
}
