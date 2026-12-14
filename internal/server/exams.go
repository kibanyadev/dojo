package server

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kibanyadev/dojo/internal/exam/eligibility"
	"github.com/kibanyadev/dojo/internal/server/repo"
	"github.com/kibanyadev/dojo/internal/sshkey"
)

const (
	examsPath    = "/v1/exams"
	maxExamsBody = 8 << 10
)

// ExamStore is what the exam routes read and write (design 3.13).
type ExamStore interface {
	ExamRules(ctx context.Context, learner pgtype.UUID, role string) (repo.ExamRules, error)
	StartExamPreflight(ctx context.Context, p repo.StartExamPreflightParams) (repo.StartExamPreflightResult, error)
	CurrentExamAttempt(ctx context.Context, learner pgtype.UUID) (repo.ExamAttemptView, bool, error)
	PutExamPreflight(ctx context.Context, p repo.PutExamPreflightParams) (repo.ExamAttemptView, error)
	CancelExam(ctx context.Context, learner pgtype.UUID) (bool, error)
	StartExam(ctx context.Context, learner pgtype.UUID) (repo.ExamAttemptView, error)
	ExamTerminal(ctx context.Context, learner pgtype.UUID) (repo.ExamTerminalTarget, error)
	ExamTerminalStatus(ctx context.Context, learner, attempt pgtype.UUID) (repo.ExamTerminalStatus, error)
	PauseExam(ctx context.Context, learner pgtype.UUID) (pgtype.UUID, error)
	ResumeExam(ctx context.Context, learner pgtype.UUID) (pgtype.UUID, error)
	SaveExamAnswer(ctx context.Context, learner pgtype.UUID, item, body string) (time.Time, error)
	SubmitExam(ctx context.Context, learner pgtype.UUID) error
	SaveExamDefend(ctx context.Context, learner pgtype.UUID, n int, answer string) (time.Time, error)
	CloseExamDefendByLearner(ctx context.Context, learner pgtype.UUID, skipped bool) error
	AppealExam(ctx context.Context, learner, attempt pgtype.UUID, reason string) error
}

// Exams serves the exam routes of design 3.13. Each answer comes from the session, never from the URL's learner.
// Gateway, Terminals and Origin are the ones the lab routes use, built once in cmd/; nil Gateway leaves the ssh block
// out and nil Terminals answers the terminal route 404. Access is the one the sweeper uses, built once in cmd/; nil
// leaves the machine to the sweeper's next pass.
type Exams struct {
	Store     ExamStore
	Access    *ExamAccess
	Gateway   *Gateway
	Terminals TerminalDialer
	Origin    string
	termLimit Limiter // set by New from RateLimits.Terminal
}

var (
	roleSlugPattern   = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
	cliVersionPattern = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z._+-]{0,31}$`)
)

type examRef struct {
	ID    string `json:"id"`
	State string `json:"state"`
}

type examRulesView struct {
	Role           string               `json:"role"`
	Title          string               `json:"title"`
	Ready          bool                 `json:"ready"`
	DurationS      int32                `json:"duration_s"`
	PauseS         int32                `json:"pause_s"`
	PassItems      int16                `json:"pass_items"`
	ItemsTotal     int                  `json:"items_total"`
	TimeFactor     float64              `json:"time_factor"`
	Parts          json.RawMessage      `json:"parts"`
	TestOutAllowed bool                 `json:"test_out_allowed"`
	CanStart       bool                 `json:"can_start"`
	Reasons        []eligibility.Reason `json:"reasons"`
	Passed         bool                 `json:"passed"`
	Current        *examRef             `json:"current"`
	Gateway        *examGatewayView     `json:"gateway,omitempty"`
}

// examGatewayView is where dojo exam check handshakes before any machine exists: the public address and host key
// of the SSH gateway, never a user or a credential.
type examGatewayView struct {
	Host    string `json:"host"`
	Port    int    `json:"port"`
	HostKey string `json:"host_key"`
}

func examRulesObject(r repo.ExamRules) examRulesView {
	v := examRulesView{Role: r.Role.Slug, Title: r.Role.Title, Ready: r.Ready, ItemsTotal: r.Items, TimeFactor: r.TimeFactor,
		Parts: json.RawMessage("[]"), CanStart: len(r.Reasons) == 0, Reasons: r.Reasons, Passed: r.Passed}
	if r.Def != nil {
		v.DurationS, v.PauseS, v.PassItems, v.TestOutAllowed = r.Def.DurationS, r.Def.PauseS, r.Def.PassItems, r.Def.TestOut
		v.Parts = r.Def.Parts
	}
	if r.Current != nil {
		v.Current = &examRef{ID: uuidText(r.Current.ID), State: r.Current.State}
	}
	return v
}

type examClock struct {
	StartedAt   *string `json:"started_at"`
	Deadline    *string `json:"deadline"`
	PausedAt    *string `json:"paused_at"`
	PauseUsed   bool    `json:"pause_used"`
	PauseS      int32   `json:"pause_s"`
	PauseEndsAt *string `json:"pause_ends_at"`
}

type examCheck struct {
	ID      string `json:"id"`
	Status  string `json:"status"`
	Version string `json:"version,omitempty"`
}

// examAttemptView is the attempt object (design 3.13). This build draws it up to the parts of a running attempt:
// defend is null before submit and result is set for the states that carry no detail.
type examAttemptView struct {
	ID           string          `json:"id"`
	Role         string          `json:"role"`
	RoleTitle    string          `json:"role_title"`
	State        string          `json:"state"`
	TestOut      bool            `json:"test_out"`
	ServerNow    string          `json:"server_now"`
	TimeFactor   float64         `json:"time_factor"`
	Clock        examClock       `json:"clock"`
	Preflight    []examCheck     `json:"preflight,omitempty"`
	Machine      *examMachine    `json:"machine,omitempty"`
	Parts        []examPart      `json:"parts,omitempty"`
	SubmittedAt  *string         `json:"submitted_at"`
	SubmitReason *string         `json:"submit_reason"`
	Defend       any             `json:"defend"`
	Result       map[string]any  `json:"result"`
	Appeal       *examAppealView `json:"appeal"`
}

func examAttemptObject(v repo.ExamAttemptView, now time.Time) examAttemptView {
	r := v.Row
	out := examAttemptView{ID: uuidText(r.ID), Role: r.RoleSlug, RoleTitle: r.RoleTitle, State: r.State, TestOut: r.TestOut,
		ServerNow: now.UTC().Format(time.RFC3339), TimeFactor: r.TimeFactor,
		Clock:       examClock{StartedAt: timePtr(r.StartedAt), Deadline: timePtr(r.Deadline), PausedAt: timePtr(r.PausedAt), PauseUsed: r.PauseUsed, PauseS: r.PauseS},
		SubmittedAt: timePtr(r.SubmittedAt), SubmitReason: textPtr(r.SubmitReason)}
	if r.PausedAt.Valid {
		out.Clock.PauseEndsAt = timePtr(pgtype.Timestamptz{Time: r.PausedAt.Time.Add(time.Duration(r.PauseS) * time.Second), Valid: true})
	}
	out.Machine = examMachineObject(v.Machine)
	if v.Work != nil {
		out.Parts = examParts(v.Work)
	}
	if v.Defend != nil {
		out.Defend = examDefendObject(v.Defend)
	}
	switch r.State {
	case "published", "appealed":
		if v.Result != nil {
			out.Result = examResultObject(v.Result)
			out.Result["appeal_until"] = appealUntil(v, now)
		}
		out.Appeal = examAppealObject(v.Appeal)
	case "preflight":
		out.Preflight = examPreflightLines(v)
	case "grade_pending":
		out.Result = map[string]any{"result": "pending"}
	case "voided":
		out.Result = map[string]any{"result": "voided"}
	case "lost":
		out.Result = map[string]any{"result": "not_counted", "lost_at": timePtr(r.LostAt)}
	}
	return out
}

type examResultItem struct {
	Code    string `json:"code"`
	Title   string `json:"title"`
	Passed  bool   `json:"passed"`
	Summary string `json:"summary"`
}

func examResultObject(r *repo.ExamResult) map[string]any {
	items := make([]examResultItem, 0, len(r.Items))
	for _, it := range r.Items {
		items = append(items, examResultItem{Code: it.Code, Title: it.Title, Passed: it.Passed, Summary: it.Summary})
	}
	return map[string]any{"result": r.Result, "items_passed": r.ItemsPassed, "pass_items": r.PassItems,
		"published_at": timePtr(r.PublishedAt), "retry_after": timePtr(r.RetryAfter), "items": items}
}

// examMachine is the attempt's machine block: the lab object's steps and state, and the gateway while it is reachable.
type examMachine struct {
	State     string    `json:"state"`
	Steps     []labStep `json:"steps"`
	ReadyAt   *string   `json:"ready_at"`
	EndReason *string   `json:"end_reason"`
	SSH       *labSSH   `json:"ssh,omitempty"`
	runnerID  string
	reachable bool
}

func examMachineObject(m *repo.ExamMachine) *examMachine {
	if m == nil {
		return nil
	}
	return &examMachine{State: m.State, Steps: labSteps(m.State, m.Step, m.KeyAuthorized), ReadyAt: timePtr(m.ReadyAt), EndReason: textPtr(m.EndReason),
		runnerID: uuidText(m.RunnerID), reachable: (m.State == "ready" || m.State == "running") && m.Access == "open" && m.RunnerID.Valid}
}

// object draws the attempt with the ssh block while the machine is reachable (access open, R56).
func (e *Exams) object(ctx context.Context, v repo.ExamAttemptView) examAttemptView {
	out := examAttemptObject(v, time.Now())
	if m := out.Machine; m != nil && m.reachable && e.Gateway != nil {
		if key := e.Gateway.HostKey(ctx); key != "" {
			m.SSH = &labSSH{Host: e.Gateway.Host, Port: e.Gateway.Port, User: m.runnerID, HostKey: key}
		}
	}
	return out
}

func okStatus(ok bool) string {
	if ok {
		return "ok"
	}
	return "failed"
}

// examPreflightLines are the six lines of R60: the server's three block Start; the CLI's three come from its last
// report, `unknown` without one, and only ever warn.
func examPreflightLines(v repo.ExamAttemptView) []examCheck {
	c := v.Checks
	if c == nil {
		c = &repo.ExamServerChecks{}
	}
	lines := []examCheck{{ID: "rules", Status: okStatus(c.Rules)}, {ID: "hosted_lab", Status: okStatus(c.HostedLab)}, {ID: "exam_slot", Status: okStatus(c.ExamSlot)}}
	var rep struct {
		CLIVersion string `json:"cli_version"`
		SSH        string `json:"ssh"`
		LocalLab   *bool  `json:"local_lab"`
	}
	have := json.Unmarshal(v.Row.Preflight, &rep) == nil && rep.CLIVersion != ""
	if !have {
		return append(lines, examCheck{ID: "cli_version", Status: "unknown"}, examCheck{ID: "ssh", Status: "unknown"}, examCheck{ID: "local_lab", Status: "unknown"})
	}
	ver := examCheck{ID: "cli_version", Status: "ok", Version: rep.CLIVersion}
	if !versionAtLeast(rep.CLIVersion, v.MinCLI) {
		ver.Status = "warn"
	}
	ssh := examCheck{ID: "ssh", Status: "unknown"}
	switch rep.SSH {
	case "ok":
		ssh.Status = "ok"
	case "failed":
		ssh.Status = "warn"
	case "skipped":
		ssh.Status = "skipped"
	}
	lab := examCheck{ID: "local_lab", Status: "unknown"}
	if rep.LocalLab != nil {
		lab.Status = "ok"
		if *rep.LocalLab {
			lab.Status = "warn"
		}
	}
	return append(lines, ver, ssh, lab)
}

// versionAtLeast compares the leading x.y.z of two versions (a leading v and any suffix are ignored). A version it
// cannot read is below any minimum.
func versionAtLeast(have, min string) bool {
	h, ok := parseVersion(have)
	if !ok {
		return false
	}
	m, ok := parseVersion(min)
	if !ok {
		return true
	}
	for i := range h {
		if h[i] != m[i] {
			return h[i] > m[i]
		}
	}
	return true
}

func parseVersion(s string) (v [3]int, ok bool) {
	s = strings.TrimPrefix(s, "v")
	if i := strings.IndexAny(s, "-+"); i >= 0 {
		s = s[:i]
	}
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return v, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return v, false
		}
		v[i] = n
	}
	return v, true
}

func roleOf(r *http.Request) (string, bool) {
	slug := r.PathValue("role")
	return slug, len(slug) <= 64 && roleSlugPattern.MatchString(slug)
}

// rules serves GET /v1/exams/{role}.
func (e *Exams) rules(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	p, _ := principalOf(r.Context())
	slug, ok := roleOf(r)
	if !ok {
		writeError(w, http.StatusNotFound, "not_found")
		return
	}
	rules, err := e.Store.ExamRules(r.Context(), p.learner, slug)
	switch {
	case errors.Is(err, repo.ErrExamNotFound):
		writeError(w, http.StatusNotFound, "not_found")
	case errors.Is(err, repo.ErrLearnerGone):
		writeError(w, http.StatusUnauthorized, "unauthenticated")
	case err != nil:
		slog.Error("exam rules failed", "route", r.Pattern, "error", err)
		writeError(w, http.StatusInternalServerError, "server_error")
	default:
		v := examRulesObject(rules)
		if e.Gateway != nil {
			if key := e.Gateway.CachedOrRefresh(); key != "" {
				v.Gateway = &examGatewayView{Host: e.Gateway.Host, Port: e.Gateway.Port, HostKey: key}
			}
		}
		writeJSON(w, http.StatusOK, v)
	}
}

// jsonBody decodes a strict JSON body into dst. An empty body is allowed when optional.
func jsonBody(w http.ResponseWriter, r *http.Request, dst any, optional bool) bool {
	return jsonBodyMax(w, r, dst, optional, maxExamsBody)
}

// jsonBodyMax is jsonBody with its own bound on the body's size.
func jsonBodyMax(w http.ResponseWriter, r *http.Request, dst any, optional bool, limit int64) bool {
	body := bufio.NewReader(http.MaxBytesReader(w, r.Body, limit))
	if _, err := body.Peek(1); optional && errors.Is(err, io.EOF) {
		return true
	}
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		return false
	}
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	err := dec.Decode(dst)
	if errors.Is(err, io.EOF) && optional {
		return true
	}
	return err == nil && dec.Decode(&struct{}{}) == io.EOF
}

// startAttempt serves POST /v1/exams/{role}/attempts.
func (e *Exams) startAttempt(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	p, _ := principalOf(r.Context())
	slug, ok := roleOf(r)
	if !ok {
		writeError(w, http.StatusNotFound, "not_found")
		return
	}
	var req struct {
		TestOut bool `json:"test_out"`
	}
	if !jsonBody(w, r, &req, true) {
		writeError(w, http.StatusBadRequest, "bad_request")
		return
	}
	res, err := e.Store.StartExamPreflight(context.WithoutCancel(r.Context()), repo.StartExamPreflightParams{LearnerID: p.learner, Role: slug, TestOut: req.TestOut})
	var no *repo.ExamNotEligibleError
	switch {
	case errors.As(err, &no):
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "exam_not_eligible", "reasons": no.Reasons})
	case errors.Is(err, repo.ErrExamNotFound), errors.Is(err, repo.ErrExamAttemptGone):
		writeError(w, http.StatusNotFound, "not_found")
	case errors.Is(err, repo.ErrLearnerGone):
		writeError(w, http.StatusUnauthorized, "unauthenticated")
	case err != nil:
		slog.Error("start exam attempt failed", "route", r.Pattern, "error", err)
		writeError(w, http.StatusInternalServerError, "server_error")
	case res.Created:
		writeJSON(w, http.StatusCreated, map[string]any{"attempt": e.object(r.Context(), res.Attempt)})
	default:
		writeJSON(w, http.StatusOK, map[string]any{"attempt": e.object(r.Context(), res.Attempt)})
	}
}

// current serves GET /v1/exams/current: the learner's current attempt or null.
func (e *Exams) current(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	p, _ := principalOf(r.Context())
	v, found, err := e.Store.CurrentExamAttempt(r.Context(), p.learner)
	switch {
	case err != nil:
		slog.Error("current exam attempt failed", "route", r.Pattern, "error", err)
		writeError(w, http.StatusInternalServerError, "server_error")
	case !found:
		writeJSON(w, http.StatusOK, map[string]any{"attempt": nil})
	default:
		writeJSON(w, http.StatusOK, map[string]any{"attempt": e.object(r.Context(), v)})
	}
}

// putPreflight serves PUT /v1/exams/current/preflight.
func (e *Exams) putPreflight(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	p, _ := principalOf(r.Context())
	var req struct {
		CLIVersion   *string `json:"cli_version"`
		SSH          *string `json:"ssh"`
		LocalLab     *bool   `json:"local_lab"`
		SSHPublicKey *string `json:"ssh_public_key"`
	}
	if !jsonBody(w, r, &req, false) || req.CLIVersion == nil || req.SSH == nil || req.LocalLab == nil ||
		!cliVersionPattern.MatchString(*req.CLIVersion) || (*req.SSH != "ok" && *req.SSH != "failed" && *req.SSH != "skipped") ||
		(req.SSHPublicKey != nil && !p.bearer) {
		writeError(w, http.StatusBadRequest, "bad_request")
		return
	}
	in := repo.PutExamPreflightParams{LearnerID: p.learner, Report: repo.ExamPreflightReport{
		CLIVersion: *req.CLIVersion, SSH: *req.SSH, LocalLab: *req.LocalLab, ReportedAt: time.Now().UTC().Format(time.RFC3339)}}
	if req.SSHPublicKey != nil {
		key, err := sshkey.Parse(*req.SSHPublicKey)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_key")
			return
		}
		in.Key, in.CLIToken = key, p.cliToken
	}
	v, err := e.Store.PutExamPreflight(context.WithoutCancel(r.Context()), in)
	switch {
	case errors.Is(err, repo.ErrNotPreflight):
		writeError(w, http.StatusConflict, "not_preflight")
	case errors.Is(err, repo.ErrExamAttemptGone):
		writeError(w, http.StatusNotFound, "not_found")
	case errors.Is(err, repo.ErrLearnerGone):
		writeError(w, http.StatusUnauthorized, "unauthenticated")
	case err != nil:
		slog.Error("exam preflight failed", "route", r.Pattern, "error", err)
		writeError(w, http.StatusInternalServerError, "server_error")
	default:
		writeJSON(w, http.StatusOK, map[string]any{"attempt": e.object(r.Context(), v)})
	}
}

// begin serves POST /v1/exams/current/start: the learner confirms the time, the attempt goes to preparing (R50, R51).
func (e *Exams) begin(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	p, _ := principalOf(r.Context())
	var req struct {
		ConfirmTime bool `json:"confirm_time"`
	}
	if !jsonBody(w, r, &req, false) || !req.ConfirmTime {
		writeError(w, http.StatusBadRequest, "bad_request")
		return
	}
	v, err := e.Store.StartExam(context.WithoutCancel(r.Context()), p.learner)
	var no *repo.ExamNotEligibleError
	switch {
	case errors.As(err, &no):
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "exam_not_eligible", "reasons": no.Reasons})
	case errors.Is(err, repo.ErrNotPreflight):
		writeError(w, http.StatusConflict, "not_preflight")
	case errors.Is(err, repo.ErrLabActive):
		writeError(w, http.StatusConflict, "lab_open")
	case errors.Is(err, repo.ErrExamFull):
		writeError(w, http.StatusServiceUnavailable, "exam_full")
	case errors.Is(err, repo.ErrExamNotFound), errors.Is(err, repo.ErrExamAttemptGone):
		writeError(w, http.StatusNotFound, "not_found")
	case errors.Is(err, repo.ErrLearnerGone):
		writeError(w, http.StatusUnauthorized, "unauthenticated")
	case err != nil:
		slog.Error("start exam failed", "route", r.Pattern, "error", err)
		writeError(w, http.StatusInternalServerError, "server_error")
	default:
		writeJSON(w, http.StatusAccepted, map[string]any{"attempt": e.object(r.Context(), v)})
	}
}

// cancel serves DELETE /v1/exams/current: 204 for a canceled attempt, and also when there is none (a repeat cancel).
func (e *Exams) cancel(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	p, _ := principalOf(r.Context())
	_, err := e.Store.CancelExam(context.WithoutCancel(r.Context()), p.learner)
	switch {
	case errors.Is(err, repo.ErrExamStarted):
		writeError(w, http.StatusConflict, "exam_started")
	case errors.Is(err, repo.ErrLearnerGone):
		writeError(w, http.StatusUnauthorized, "unauthenticated")
	case err != nil:
		slog.Error("cancel exam failed", "route", r.Pattern, "error", err)
		writeError(w, http.StatusInternalServerError, "server_error")
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

// settle runs the runner step of a pause or resume (R56) and answers with the attempt. The state change has committed,
// so a runner failure is logged and left to the sweeper's next pass; the learner is never failed by it.
func (e *Exams) settle(w http.ResponseWriter, r *http.Request, learner, attempt pgtype.UUID) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), examAccessTimeout)
	defer cancel()
	if _, err := e.Access.Sync(ctx, repo.ExamDue{Learner: learner, Attempt: attempt}); err != nil {
		slog.Error("exam access sync failed", "route", r.Pattern, "attempt", uuidText(attempt), "error", err)
	}
	cancel()
	v, found, err := e.Store.CurrentExamAttempt(r.Context(), learner)
	if err != nil || !found {
		slog.Error("current exam attempt failed", "route", r.Pattern, "attempt", uuidText(attempt), "error", err)
		writeError(w, http.StatusInternalServerError, "server_error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"attempt": e.object(r.Context(), v)})
}

// pause serves POST /v1/exams/current/pause: the attempt's one pause (R56).
func (e *Exams) pause(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	p, _ := principalOf(r.Context())
	attempt, err := e.Store.PauseExam(context.WithoutCancel(r.Context()), p.learner)
	switch {
	case errors.Is(err, repo.ErrPauseUsed):
		writeError(w, http.StatusConflict, "pause_used")
	case errors.Is(err, repo.ErrNoPause):
		writeError(w, http.StatusConflict, "no_pause")
	case errors.Is(err, repo.ErrExamNotRunning):
		writeError(w, http.StatusConflict, "exam_not_running")
	case errors.Is(err, repo.ErrLearnerGone):
		writeError(w, http.StatusUnauthorized, "unauthenticated")
	case err != nil:
		slog.Error("pause exam failed", "route", r.Pattern, "error", err)
		writeError(w, http.StatusInternalServerError, "server_error")
	default:
		e.settle(w, r, p.learner, attempt)
	}
}

// resume serves POST /v1/exams/current/resume: the deadline moves by the time paused and the key goes back (R56).
func (e *Exams) resume(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	p, _ := principalOf(r.Context())
	attempt, err := e.Store.ResumeExam(context.WithoutCancel(r.Context()), p.learner)
	switch {
	case errors.Is(err, repo.ErrExamNotPaused):
		writeError(w, http.StatusConflict, "exam_not_paused")
	case errors.Is(err, repo.ErrLearnerGone):
		writeError(w, http.StatusUnauthorized, "unauthenticated")
	case err != nil:
		slog.Error("resume exam failed", "route", r.Pattern, "error", err)
		writeError(w, http.StatusInternalServerError, "server_error")
	default:
		e.settle(w, r, p.learner, attempt)
	}
}
