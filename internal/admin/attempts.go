package admin

import (
	"context"
	"errors"
	"html/template"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// VoidAction is the admin_audit action of voiding an exam attempt (design 3.13, R65).
const VoidAction = "exam.void"

const (
	maxVoidReasonLen = 500
	attemptsShown    = 20
	scoringTries     = 5
	// serializationFailure is the SQLSTATE void_attempt raises when the attempt is no longer in the state shown.
	serializationFailure = "40001"
)

var (
	// ErrAttemptChanged means the attempt is no longer in the state the operator saw: nothing was written.
	ErrAttemptChanged = errors.New("attempt changed")
	errBadVoidReason  = errors.New("a reason of 1 to 500 characters is required")
)

// AttemptRow is one exam attempt as A2 lists it. It carries no answers and no scores.
type AttemptRow struct {
	ID, Username  string
	Role, Variant string
	State, Result string
	Started       *time.Time
	Submitted     *time.Time
	RetryAfter    *time.Time
	ScoringTries  int
	Published     *time.Time
	// EvidenceKept is true while the attempt's teardown_jobs row is open: its disk still exists.
	EvidenceKept bool
}

// evidenceGrace is R82's window (7 days) plus its hour of grace.
const evidenceGrace = 7*24*time.Hour + time.Hour

// EvidenceLine is A2's note on the kept disk (R82): the time it goes for a published result, or why it stays.
func (a AttemptRow) EvidenceLine() string {
	switch {
	case !a.EvidenceKept:
		return ""
	case a.State == "voided" || a.State == "lost":
		return "Evidence is being deleted."
	case a.State == "published" && a.Published != nil:
		t := a.Published.Add(evidenceGrace)
		return "Evidence kept until " + moment(&t) + "."
	}
	return "Evidence kept until the result and its appeal window end."
}

// CanVoid is true for any state but voided and lost (R65, R68).
func (a AttemptRow) CanVoid() bool { return a.State != "voided" && a.State != "lost" }

// ScoringFailed is true once the fifth scoring try failed and the attempt is still submitted.
func (a AttemptRow) ScoringFailed() bool {
	return a.State == "submitted" && a.ScoringTries >= scoringTries
}

// StateLabel is the state as the page prints it.
func (a AttemptRow) StateLabel() string {
	switch {
	case a.State == "lost":
		return "Machine lost, not counted"
	case a.ScoringFailed():
		return "Scoring failed"
	case a.State == "grade_pending":
		return "Waiting for review"
	}
	return strings.ToUpper(a.State[:1]) + strings.ReplaceAll(a.State[1:], "_", " ")
}

// ResultLabel is the result as the page prints it.
func (a AttemptRow) ResultLabel() string {
	switch a.Result {
	case "passed":
		return "Passed"
	case "not_yet":
		return "Not yet"
	}
	return "-"
}

func moment(t *time.Time) string {
	if t == nil {
		return "-"
	}
	return t.UTC().Format("2 January 2006, 15:04")
}

// StartedAt, SubmittedAt and RetryDate print the times of the row, in UTC.
func (a AttemptRow) StartedAt() string   { return moment(a.Started) }
func (a AttemptRow) SubmittedAt() string { return moment(a.Submitted) }
func (a AttemptRow) RetryDate() string   { return moment(a.RetryAfter) }

const attemptColumns = `ea.id::text, l.username, r.title, coalesce(ea.variant_id, ''), ea.state, coalesce(ea.result, ''),
	ea.started_at, ea.submitted_at, ea.retry_after, ea.score_tries, ea.published_at,
	EXISTS (SELECT 1 FROM teardown_jobs tj WHERE tj.attempt_id = ea.id AND tj.done_at IS NULL)`

func scanAttempt(row pgx.Row) (AttemptRow, error) {
	var a AttemptRow
	err := row.Scan(&a.ID, &a.Username, &a.Role, &a.Variant, &a.State, &a.Result, &a.Started, &a.Submitted, &a.RetryAfter, &a.ScoringTries, &a.Published, &a.EvidenceKept)
	return a, err
}

// attempts reads the learner's attempts inside the view transaction: the newest attemptsShown, or all of
// them. It asks for one row more than it shows to know whether older ones exist.
func attempts(ctx context.Context, tx pgx.Tx, v *LearnerView, all bool) error {
	limit := attemptsShown + 1
	if all {
		limit = 1 << 30
	}
	rows, err := tx.Query(ctx, `SELECT `+attemptColumns+`
		FROM exam_attempts ea JOIN learners l ON l.id = ea.learner_id JOIN roles r ON r.id = ea.role_id
		WHERE ea.learner_id = $1::uuid ORDER BY ea.created_at DESC, ea.id DESC LIMIT $2`, v.ID, limit)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		a, err := scanAttempt(rows)
		if err != nil {
			return err
		}
		v.Attempts = append(v.Attempts, a)
	}
	if !all && len(v.Attempts) > attemptsShown {
		v.Attempts, v.MoreAttempts = v.Attempts[:attemptsShown], true
	}
	return rows.Err()
}

// Attempt implements LearnerStore.
func (s PGLearners) Attempt(ctx context.Context, learnerID, attemptID string) (AttemptRow, error) {
	if !uuidShape.MatchString(learnerID) || !uuidShape.MatchString(attemptID) {
		return AttemptRow{}, ErrNotFound
	}
	a, err := scanAttempt(s.Pool.QueryRow(ctx, `SELECT `+attemptColumns+`
		FROM exam_attempts ea JOIN learners l ON l.id = ea.learner_id JOIN roles r ON r.id = ea.role_id
		WHERE ea.id = $1::uuid AND ea.learner_id = $2::uuid`, attemptID, learnerID))
	if errors.Is(err, pgx.ErrNoRows) {
		return AttemptRow{}, ErrNotFound
	}
	return a, err
}

// VoidAttempt implements LearnerStore. void_attempt takes the locks in the design's order (learner,
// attempt, machine) and ends the live machine; it is the only writer here. The state is read first
// to refuse a stale form early; void_attempt compares it again after its own lock, so a move between
// the read and the lock refuses too and the audit row names the state that was voided.
func (s PGLearners) VoidAttempt(ctx context.Context, op Operator, learnerID, attemptID, expectedState, reason string) error {
	reason = strings.TrimSpace(reason)
	if reason == "" || utf8.RuneCountInString(reason) > maxVoidReasonLen {
		return errBadVoidReason
	}
	cur, err := s.Attempt(ctx, learnerID, attemptID)
	if err != nil {
		return err
	}
	if cur.State != expectedState || !cur.CanVoid() {
		return ErrAttemptChanged
	}
	before, after := map[string]any{"state": cur.State}, map[string]any{"state": "voided"}
	if cur.Result != "" {
		before["result"], after["result"] = cur.Result, nil
	}
	entry := AuditEntry{Action: VoidAction, TargetType: "exam_attempt", TargetID: cur.ID, Reason: reason, Before: before, After: after}
	return WithAudit(ctx, s.Pool, op, entry, func(tx pgx.Tx) error {
		var done bool
		err := tx.QueryRow(ctx, `SELECT void_attempt($1::uuid, $2, $3)`, cur.ID, reason, expectedState).Scan(&done)
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == serializationFailure {
			return ErrAttemptChanged
		}
		if err != nil {
			return err
		}
		if !done {
			return ErrAttemptChanged
		}
		return nil
	})
}

var voidPage = template.Must(template.New("void").Parse(layoutTemplates + `{{template "head" .}}
<p class="back"><a href="/learners/{{.A.LearnerID}}">Back to @{{.A.Username}}</a></p>
<h1>Void exam attempt</h1>
{{if .Error}}<p class="alert" role="alert">{{.Error}}</p>{{end}}
<section class="card" aria-labelledby="attempt"><h2 id="attempt">The attempt</h2>
<dl><dt>Role</dt><dd>{{.A.Role}}</dd><dt>Work day</dt><dd>{{if .A.Variant}}{{.A.Variant}}{{else}}-{{end}}</dd>
<dt>State</dt><dd>{{.A.StateLabel}}</dd><dt>Started (UTC)</dt><dd>{{.A.StartedAt}}</dd><dt>Result</dt><dd>{{.A.ResultLabel}}</dd></dl></section>
{{if .Form}}<section class="card" aria-labelledby="change"><h2 id="change">What will change</h2>
<ul class="effects"><li>The result and the retry date are dropped, a role pass is removed, a running machine is destroyed. The learner can start again at once.</li>
<li>The learner gets an inbox message. No email is sent.</li></ul></section>
<form class="card stack" method="post" action="/learners/{{.A.LearnerID}}/attempts/{{.A.ID}}/void">
<input type="hidden" name="csrf_token" value="{{.CSRF}}"><input type="hidden" name="expected_state" value="{{.A.State}}">
<div class="field"><label for="reason">Reason (required, kept in the audit log)</label>
<textarea id="reason" name="reason" aria-describedby="reason-hint" rows="4" cols="60" maxlength="500" required>{{.Reason}}</textarea>
<span class="hint" id="reason-hint">1 to 500 characters. Do not put personal data in the reason.</span></div>
<div class="row"><a class="btn" href="/learners/{{.A.LearnerID}}">Cancel</a><button class="btn btn-danger" type="submit">Void attempt</button></div>
</form>{{end}}
{{template "foot" .}}`))

type voidData struct {
	Title, CSRF, Error, Reason string
	A                          voidAttempt
	Form                       bool
}

// voidAttempt adds the learner id the page links back to.
type voidAttempt struct {
	AttemptRow
	LearnerID string
}

func (l *lookup) voidData(r *http.Request, a AttemptRow) voidData {
	d := voidData{Title: "Void attempt", CSRF: csrfFrom(r.Context()), A: voidAttempt{a, r.PathValue("id")}, Form: true}
	if !a.CanVoid() {
		d.Form = false
		d.Error = "This attempt cannot be voided. Nothing was changed."
	}
	return d
}

func (l *lookup) confirmVoid(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), lookupTimeout)
	defer cancel()
	a, err := l.Learners.Attempt(ctx, r.PathValue("id"), r.PathValue("attempt"))
	if !l.attemptOK(w, r, err) {
		return
	}
	d, code := l.voidData(r, a), http.StatusOK
	if !d.Form {
		code = http.StatusConflict
	}
	render(w, code, voidPage, d)
}

func (l *lookup) actVoid(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), lookupTimeout)
	defer cancel()
	a, err := l.Learners.Attempt(ctx, r.PathValue("id"), r.PathValue("attempt"))
	if !l.attemptOK(w, r, err) {
		return
	}
	d := l.voidData(r, a)
	if !d.Form {
		render(w, http.StatusConflict, voidPage, d)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	d.Reason = strings.TrimSpace(r.PostForm.Get("reason"))
	err = l.Learners.VoidAttempt(ctx, operatorFrom(r.Context()), d.A.LearnerID, a.ID, r.PostForm.Get("expected_state"), d.Reason)
	switch {
	case errors.Is(err, errBadVoidReason):
		d.Error = "Write a reason of 1 to 500 characters. Nothing was changed."
		render(w, http.StatusBadRequest, voidPage, d)
	case errors.Is(err, ErrAttemptChanged):
		d.Form, d.Error = false, "This attempt changed just now. Open it again to see its state. Nothing was changed."
		render(w, http.StatusConflict, voidPage, d)
	case errors.Is(err, ErrNotFound):
		http.NotFound(w, r)
	case err != nil:
		slog.Error("attempt void failed", "route", r.Pattern, "error", oneLine(err))
		http.Error(w, "change failed", http.StatusInternalServerError)
	default:
		http.Redirect(w, r, "/learners/"+d.A.LearnerID, http.StatusSeeOther)
	}
}

func (l *lookup) attemptOK(w http.ResponseWriter, r *http.Request, err error) bool {
	switch {
	case err == nil:
		return true
	case errors.Is(err, ErrNotFound):
		http.NotFound(w, r)
	default:
		slog.Error("attempt lookup failed", "route", r.Pattern, "error", oneLine(err))
		http.Error(w, "lookup failed", http.StatusInternalServerError)
	}
	return false
}
