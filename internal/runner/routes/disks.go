package routes

import (
	"context"
	"encoding/json"
	"io"
	"mime"
	"net/http"

	"github.com/kibanyadev/dojo/internal/exam/checks"
	"github.com/kibanyadev/dojo/internal/runner/backend"
	"github.com/kibanyadev/dojo/internal/runnerapi"
)

func disk(d backend.Disk) runnerapi.Disk { return runnerapi.Disk{ID: d.ID, DetachedAt: d.DetachedAt} }

// detach stops an exam machine and takes its disk out of the machine's lifetime (R71); a lab is never stopped.
func (h *handler) detach(w http.ResponseWriter, r *http.Request) {
	id, ok := machineID(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), DetachTimeout)
	defer cancel()
	inst, ok := h.find(ctx, w, "detach", id)
	if !ok {
		return
	}
	if inst.Kind != backend.KindExam {
		h.fail(w, "detach", id.String(), backend.ErrKindMismatch)
		return
	}
	if err := h.Backend.Stop(ctx, inst); err != nil {
		h.fail(w, "detach", id.String(), err)
		return
	}
	d, err := h.Backend.DetachDisk(ctx, inst)
	if err != nil {
		h.fail(w, "detach", id.String(), err)
		return
	}
	h.Activity.End(id.String())
	reply(w, http.StatusOK, runnerapi.Detached{Disk: disk(d)})
}

// check reads a detached disk on a one-use checker. The body is the request of internal/exam/checks, validated
// here and passed on as received; the answer is dojo-check's own bytes, never parsed beyond its size and syntax.
func (h *handler) check(w http.ResponseWriter, r *http.Request) {
	id, ok := machineID(w, r)
	if !ok {
		return
	}
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		badRequest(w)
		return
	}
	spec, err := io.ReadAll(http.MaxBytesReader(w, r.Body, backend.MaxCheckSpec))
	if err != nil {
		badRequest(w)
		return
	}
	if _, err := checks.ParseRequest(spec); err != nil {
		badRequest(w)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), CheckRouteTimeout)
	defer cancel()
	res, err := h.Backend.CheckDisk(ctx, backend.Disk{ID: id.String()}, backend.CheckRequest{Spec: spec, Timeout: backend.CheckTimeout})
	if err != nil {
		h.failAs(w, "check", id.String(), err, "checker_failed")
		return
	}
	if len(res.Output) > checks.MaxAnswerBytes || !json.Valid(res.Output) {
		h.Log.Error("runner call failed", "op", "check", "machine", id.String(), "error", "the answer is over 16 KiB or not JSON")
		reply(w, http.StatusBadGateway, errBody("checker_failed"))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(res.Output)
}

func (h *handler) deleteDisk(w http.ResponseWriter, r *http.Request) {
	id, ok := machineID(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), DeleteDiskTimeout)
	defer cancel()
	if err := h.Backend.DeleteDisk(ctx, backend.Disk{ID: id.String()}); err != nil {
		h.fail(w, "delete_disk", id.String(), err)
		return
	}
	noContent(w)
}

func (h *handler) listDisks(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), ListDisksTimeout)
	defer cancel()
	list, err := h.Backend.ListDisks(ctx)
	if err != nil {
		h.fail(w, "list_disks", "", err)
		return
	}
	out := make([]runnerapi.Disk, 0, len(list))
	for _, d := range list {
		out = append(out, disk(d))
	}
	reply(w, http.StatusOK, map[string]any{"disks": out})
}
