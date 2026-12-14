// Package routes is the runner's HTTP API (technical design 3.11, "Runner API"): one route per machine
// step, each synchronous and idempotent by machine id. The mTLS listener serves all of it; the loopback
// listener serves HealthOnly.
package routes

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kibanyadev/dojo/internal/runner/activity"
	"github.com/kibanyadev/dojo/internal/runner/backend"
	"github.com/kibanyadev/dojo/internal/runner/control"
	"github.com/kibanyadev/dojo/internal/runnerapi"
	"github.com/kibanyadev/dojo/internal/sshkey"
)

const (
	// MaxBody is the largest request body (3.11).
	MaxBody = 2 << 20
	// MaxScript is the largest setup script once decoded.
	MaxScript = 1 << 20
	// LearnerKeyPath is where the learner's public key lives on a machine; control.WriteFile allows only this path.
	LearnerKeyPath = "/usr/local/lib/dojo/learner.pub"
)

// The runner's own limits, each below the API client's so the 504 arrives first (create 160 s, setup 130 s,
// keys 20 s, list and assign 15 s, destroy 60 s).
const (
	CreateTimeout     = 150 * time.Second
	SetupTimeout      = 120 * time.Second
	KeysTimeout       = 15 * time.Second
	ListTimeout       = 10 * time.Second
	AssignTimeout     = 10 * time.Second
	DestroyTimeout    = 50 * time.Second
	DetachTimeout     = 90 * time.Second
	CheckRouteTimeout = 120 * time.Second
	DeleteDiskTimeout = 50 * time.Second
	ListDisksTimeout  = 10 * time.Second
	// DisconnectTimeout is how long disconnect waits for the machine's sessions to finish closing.
	DisconnectTimeout = 10 * time.Second
)

// itemRE is the 3.8 id rule: <role>/<ticket>, each part [a-z0-9]+(-[a-z0-9]+)*, 3 to 64 characters in all.
var itemRE = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*/[a-z0-9]+(-[a-z0-9]+)*$`)

// Backend is what the routes need; the container backend implements it.
type Backend interface {
	Create(ctx context.Context, spec backend.Spec) (backend.Instance, error)
	List(ctx context.Context) ([]backend.Instance, error)
	Assign(ctx context.Context, inst backend.Instance, owner backend.Owner) error
	Exec(ctx context.Context, inst backend.Instance, req backend.ExecRequest) (backend.ExecResult, error)
	WriteFile(ctx context.Context, inst backend.Instance, path string, data []byte, mode os.FileMode) error
	Destroy(ctx context.Context, inst backend.Instance) error
	Stop(ctx context.Context, inst backend.Instance) error
	DetachDisk(ctx context.Context, inst backend.Instance) (backend.Disk, error)
	CheckDisk(ctx context.Context, d backend.Disk, req backend.CheckRequest) (backend.CheckResult, error)
	DeleteDisk(ctx context.Context, d backend.Disk) error
	ListDisks(ctx context.Context) ([]backend.Disk, error)
}

// Config is what the handlers answer from.
type Config struct {
	Name        string // the backend's name for the health answer
	Backend     Backend
	Scope       string
	CertExpires time.Time
	// GatewayHostKey is the gateway's public host key, authorized-keys form (R28); empty leaves it out.
	GatewayHostKey string
	Log            *slog.Logger
	Activity       *activity.Tracker // the learners' activity (R29); New makes one when nil
	PingEvery      time.Duration     // terminal ping interval; zero means 30 s
	PongWithin     time.Duration     // a terminal drops after this long without a pong; zero means 75 s
	DisconnectWait time.Duration     // how long disconnect waits for sessions to close; zero means DisconnectTimeout
	Shells         ShellOpener       // opens the terminal's shell (3.12); nil leaves the terminal route answering 400
}

type handler struct{ Config }

// New serves every route.
func New(cfg Config) http.Handler {
	if cfg.Activity == nil {
		cfg.Activity = activity.New(nil)
	}
	h := &handler{cfg}
	mux := h.base()
	mux.HandleFunc("GET /v1/sessions", h.sessions)
	mux.HandleFunc("GET /v1/machines/{id}/terminal", h.terminal)
	mux.HandleFunc("GET /v1/machines", h.list)
	mux.HandleFunc("PUT /v1/machines/{id}", h.create)
	mux.HandleFunc("POST /v1/machines/{id}/assign", h.assign)
	mux.HandleFunc("POST /v1/machines/{id}/setup", h.setup)
	mux.HandleFunc("PUT /v1/machines/{id}/keys", h.keys)
	mux.HandleFunc("DELETE /v1/machines/{id}", h.destroy)
	mux.HandleFunc("POST /v1/machines/{id}/disconnect", h.disconnect)
	mux.HandleFunc("POST /v1/machines/{id}/detach", h.detach)
	mux.HandleFunc("POST /v1/disks/{id}/check", h.check)
	mux.HandleFunc("DELETE /v1/disks/{id}", h.deleteDisk)
	mux.HandleFunc("GET /v1/disks", h.listDisks)
	return mux
}

// HealthOnly serves GET /v1/health and nothing else: the loopback listener's handler.
func HealthOnly(cfg Config) http.Handler { return (&handler{cfg}).base() }

func (h *handler) base() *jsonMux {
	if h.Log == nil {
		h.Log = slog.Default()
	}
	m := &jsonMux{http.NewServeMux()}
	m.HandleFunc("GET /v1/health", h.health)
	return m
}

// jsonMux answers an unknown path (404) or a wrong method (405) as JSON like every other error, not as the mux's text.
type jsonMux struct{ *http.ServeMux }

func (m *jsonMux) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	hh, pattern := m.Handler(r)
	if pattern != "" {
		m.ServeMux.ServeHTTP(w, r) // sets the path values the handler reads
		return
	}
	probe := &statusProbe{h: http.Header{}}
	hh.ServeHTTP(probe, r)
	if allow := probe.h.Get("Allow"); allow != "" {
		w.Header().Set("Allow", allow)
	}
	if probe.code == http.StatusMethodNotAllowed {
		reply(w, probe.code, errBody("method_not_allowed"))
		return
	}
	reply(w, http.StatusNotFound, errBody("not_found"))
}

// statusProbe records what the mux's own error handler would have sent.
type statusProbe struct {
	h    http.Header
	code int
}

func (p *statusProbe) Header() http.Header         { return p.h }
func (p *statusProbe) WriteHeader(c int)           { p.code = c }
func (p *statusProbe) Write(b []byte) (int, error) { return len(b), nil }

func errBody(code string) map[string]string { return map[string]string{"error": code} }

func reply(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if v != nil {
		_ = json.NewEncoder(w).Encode(v)
	}
}

func noContent(w http.ResponseWriter) { w.WriteHeader(http.StatusNoContent) }

func (h *handler) health(w http.ResponseWriter, _ *http.Request) {
	exp := h.CertExpires.UTC()
	reply(w, http.StatusOK, runnerapi.Health{Backend: h.Name, Scope: h.Scope, CertExpiresAt: &exp, GatewayHostKey: h.GatewayHostKey})
}

// refusals are the backend errors a route answers as a status of their own; anything else is a 504 (our own
// deadline) or a 502. Add a case here for a new typed error.
var refusals = []struct {
	err  error
	code int
	body string
}{
	{backend.ErrKindMismatch, http.StatusConflict, "kind_mismatch"},
	{backend.ErrNotFound, http.StatusNotFound, "not_found"},
	{backend.ErrInUse, http.StatusConflict, "in_use"},
}

// fail answers a backend error: a refusal keeps its own status, our own deadline is a 504, anything else a 502,
// and the detail goes to the log only.
func (h *handler) fail(w http.ResponseWriter, op, id string, err error) {
	h.failAs(w, op, id, err, "backend_error")
}

// failAs is fail with the code of the 502 body.
func (h *handler) failAs(w http.ResponseWriter, op, id string, err error, bad string) {
	for _, r := range refusals {
		if errors.Is(err, r.err) {
			h.Log.Warn("runner call refused", "op", op, "machine", id, "error", r.err)
			reply(w, r.code, errBody(r.body))
			return
		}
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, control.ErrTimeout) {
		h.Log.Warn("runner call timed out", "op", op, "machine", id, "error", oneLine(err))
		reply(w, http.StatusGatewayTimeout, errBody("timeout"))
		return
	}
	h.Log.Error("runner call failed", "op", op, "machine", id, "error", oneLine(err))
	reply(w, http.StatusBadGateway, errBody(bad))
}

// oneLine keeps a logged error on one line: a backend error can carry request input (go/log-injection).
func oneLine(err error) string {
	s := strings.ReplaceAll(err.Error(), "\n", " ")
	return strings.ReplaceAll(s, "\r", " ")
}

func badRequest(w http.ResponseWriter) { reply(w, http.StatusBadRequest, errBody("bad_request")) }

// machineID reads {id}: only a canonical lower-case UUID is a machine.
func machineID(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	raw := r.PathValue("id")
	id, err := uuid.Parse(raw)
	if err != nil || id.String() != raw {
		badRequest(w)
		return uuid.Nil, false
	}
	return id, true
}

// decode reads one JSON object of at most MaxBody bytes with no unknown field and nothing after it.
func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		badRequest(w)
		return false
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		badRequest(w)
		return false
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		badRequest(w)
		return false
	}
	return true
}

// find returns the machine of this scope with that id; it answers 404 (or the list's failure) itself.
func (h *handler) find(ctx context.Context, w http.ResponseWriter, op string, id uuid.UUID) (backend.Instance, bool) {
	list, err := h.Backend.List(ctx)
	if err != nil {
		h.fail(w, op, id.String(), err)
		return backend.Instance{}, false
	}
	for _, m := range list {
		if m.MachineID == id {
			return m, true
		}
	}
	reply(w, http.StatusNotFound, errBody("not_found"))
	return backend.Instance{}, false
}

func (h *handler) list(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), ListTimeout)
	defer cancel()
	list, err := h.Backend.List(ctx)
	if err != nil {
		h.fail(w, "list", "", err)
		return
	}
	out := make([]runnerapi.Machine, 0, len(list))
	for _, m := range list {
		out = append(out, runnerapi.Machine{ID: m.MachineID.String(), InstanceID: m.InstanceID, Kind: m.Kind, CreatedAt: m.CreatedAt})
	}
	reply(w, http.StatusOK, map[string]any{"machines": out})
}

func (h *handler) create(w http.ResponseWriter, r *http.Request) {
	id, ok := machineID(w, r)
	if !ok {
		return
	}
	var in struct {
		Kind string `json:"kind"`
	}
	if !decode(w, r, &in) {
		return
	}
	if !backend.ValidKind(in.Kind) {
		badRequest(w)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), CreateTimeout)
	defer cancel()
	inst, err := h.Backend.Create(ctx, backend.Spec{ID: id, Kind: in.Kind})
	if err != nil {
		h.fail(w, "create", id.String(), err)
		return
	}
	reply(w, http.StatusOK, runnerapi.Instance{ID: id.String(), InstanceID: inst.InstanceID, PrivateIP: inst.PrivateIP, CreatedAt: inst.CreatedAt})
}

// validOwner is true for a canonical learner uuid and exactly one of an item id (a lab, 3 to 64 characters
// of the item pattern) and a canonical attempt uuid (an exam machine); an empty string counts as absent.
func validOwner(in runnerapi.Owner) bool {
	if l, err := uuid.Parse(in.LearnerID); err != nil || l.String() != in.LearnerID {
		return false
	}
	if (in.ItemID == "") == (in.AttemptID == "") {
		return false
	}
	if in.AttemptID != "" {
		a, err := uuid.Parse(in.AttemptID)
		return err == nil && a.String() == in.AttemptID
	}
	return len(in.ItemID) >= 3 && len(in.ItemID) <= 64 && itemRE.MatchString(in.ItemID)
}

func (h *handler) assign(w http.ResponseWriter, r *http.Request) {
	id, ok := machineID(w, r)
	if !ok {
		return
	}
	var in runnerapi.Owner
	if !decode(w, r, &in) {
		return
	}
	if !validOwner(in) {
		badRequest(w)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), AssignTimeout)
	defer cancel()
	inst, ok := h.find(ctx, w, "assign", id)
	if !ok {
		return
	}
	if err := h.Backend.Assign(ctx, inst, backend.Owner{LearnerID: in.LearnerID, ItemID: in.ItemID, AttemptID: in.AttemptID}); err != nil {
		h.fail(w, "assign", id.String(), err)
		return
	}
	noContent(w)
}

func (h *handler) setup(w http.ResponseWriter, r *http.Request) {
	id, ok := machineID(w, r)
	if !ok {
		return
	}
	var in struct {
		Script *string `json:"script"`
	}
	if !decode(w, r, &in) {
		return
	}
	if in.Script == nil {
		badRequest(w)
		return
	}
	script, err := base64.StdEncoding.DecodeString(*in.Script)
	if err != nil || len(script) > MaxScript {
		badRequest(w)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), SetupTimeout)
	defer cancel()
	inst, ok := h.find(ctx, w, "setup", id)
	if !ok {
		return
	}
	res, err := h.Backend.Exec(ctx, inst, backend.ExecRequest{Script: script, Timeout: SetupTimeout})
	if err != nil {
		h.fail(w, "setup", id.String(), err)
		return
	}
	reply(w, http.StatusOK, runnerapi.ExecResult{ExitCode: res.ExitCode, Output: string(res.Output), DurationMS: res.Duration.Milliseconds()})
}

func (h *handler) keys(w http.ResponseWriter, r *http.Request) {
	id, ok := machineID(w, r)
	if !ok {
		return
	}
	var in struct {
		Keys *[]string `json:"keys"`
	}
	if !decode(w, r, &in) {
		return
	}
	if in.Keys == nil || len(*in.Keys) > 1 {
		badRequest(w)
		return
	}
	var data []byte
	for _, k := range *in.Keys {
		canon, err := sshkey.Parse(k)
		if err != nil {
			badRequest(w)
			return
		}
		data = append(data, canon+"\n"...)
	}
	ctx, cancel := context.WithTimeout(r.Context(), KeysTimeout)
	defer cancel()
	inst, ok := h.find(ctx, w, "keys", id)
	if !ok {
		return
	}
	if err := h.Backend.WriteFile(ctx, inst, LearnerKeyPath, data, 0o644); err != nil {
		h.fail(w, "keys", id.String(), err)
		return
	}
	noContent(w)
}

func (h *handler) destroy(w http.ResponseWriter, r *http.Request) {
	id, ok := machineID(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), DestroyTimeout)
	defer cancel()
	// The kind of the listed instance goes with the call (an EC2 backend needs it); an id nothing lists is still
	// destroyed, for what a half-made machine left, with no kind.
	list, err := h.Backend.List(ctx)
	if err != nil {
		h.fail(w, "destroy", id.String(), err)
		return
	}
	inst := backend.Instance{MachineID: id}
	for _, m := range list {
		if m.MachineID == id {
			inst = m
			break
		}
	}
	if err := h.Backend.Destroy(ctx, inst); err != nil {
		h.fail(w, "destroy", id.String(), err)
		return
	}
	h.Activity.End(id.String()) // every open terminal and SSH connection of the machine ends now (3.12)
	noContent(w)
}

// disconnect closes every terminal stream and SSH connection of the machine and leaves the machine running (R56).
// It answers once the sessions have finished closing.
func (h *handler) disconnect(w http.ResponseWriter, r *http.Request) {
	id, ok := machineID(w, r)
	if !ok {
		return
	}
	wait := h.DisconnectWait
	if wait <= 0 {
		wait = DisconnectTimeout
	}
	ctx, cancel := context.WithTimeout(r.Context(), wait)
	defer cancel()
	if _, ok := h.find(ctx, w, "disconnect", id); !ok {
		return
	}
	key := id.String()
	h.Activity.Disconnect(key)
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for h.Activity.Sessions(key) > 0 {
		select {
		case <-ctx.Done():
			h.fail(w, "disconnect", key, ctx.Err())
			return
		case <-tick.C:
		}
	}
	noContent(w)
}

// sessions answers the activity of the machines that still exist (R30); an entry of a machine gone by another way is dropped.
func (h *handler) sessions(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), ListTimeout)
	defer cancel()
	list, err := h.Backend.List(ctx)
	if err != nil {
		h.fail(w, "sessions", "", err)
		return
	}
	live := make(map[string]bool, len(list))
	for _, m := range list {
		live[m.MachineID.String()] = true
	}
	h.Activity.Retain(live)
	snap := h.Activity.Snapshot()
	out := make([]runnerapi.Session, 0, len(snap))
	for _, e := range snap {
		out = append(out, runnerapi.Session{ID: e.ID, Sessions: e.Sessions, FirstSessionAt: e.FirstSessionAt, LastActivityAt: e.LastActivityAt})
	}
	reply(w, http.StatusOK, map[string]any{"machines": out})
}
