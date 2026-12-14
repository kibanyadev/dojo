package admin

import (
	"context"
	"encoding/json"
	"errors"
	"html/template"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ReviewViewAction is the admin_audit action of opening an attempt in A1 (design 3.14).
const ReviewViewAction = "exam.review.view"

const appealReasonShown = 120

// QueueAttempt is one pass waiting for a person.
type QueueAttempt struct {
	ID, Role, Variant string
	Submitted         time.Time
	WaitingS          int64
	Passed, Total     int
}

// QueueAppeal is one open appeal.
type QueueAppeal struct {
	AttemptID, Role string
	Published       *time.Time
	WaitingS        int64
	Reason          string
}

// ReviewQueue is the A1 list: passes to confirm and open appeals, each oldest first.
type ReviewQueue struct {
	Passes  []QueueAttempt
	Appeals []QueueAppeal
}

// Criterion is one rubric boolean as the scorer stored it in rubric_result.
type Criterion struct {
	ID       string `json:"id"`
	Text     string `json:"text"`
	Required bool   `json:"required"`
	Met      bool   `json:"met"`
	Evidence string `json:"evidence"`
}

// Check is one machine check line of internal_output.
type Check struct {
	ID     string `json:"id"`
	Label  string `json:"label"`
	Passed bool   `json:"passed"`
	Reason string `json:"reason"`
}

// ReviewItem is one exam item with everything A1 shows for it.
type ReviewItem struct {
	Code, Title, Kind string
	Scored, Passed    bool
	Summary           string
	Override          *bool
	OverrideBy, Note  string
	// Message and Answer are the part's message from the snapshot and the learner's reply (rubric items).
	Message, Answer string
	Criteria        []Criterion
	Unreadable      bool
	Checks          []Check
}

// DefendAnswer is one defend question and what the learner wrote.
type DefendAnswer struct{ Question, Answer string }

// ReviewAttempt is the A1 attempt page.
type ReviewAttempt struct {
	ID, LearnerID, Username, Role, Variant, State string
	Submitted                                     *time.Time
	UsedS                                         int64
	ExtraTime                                     bool
	Items                                         []ReviewItem
	Defend                                        []DefendAnswer
	AppealReason, AppealState                     string
	YouPublished                                  bool
	// AppealID, PassItems and Form feed the A1 actions: the open appeal's id, the items needed to pass
	// and the JSON of the form the operator sees, sent back as `expected`.
	AppealID  string
	PassItems int
	Form      string
}

// ReviewStore is the A1 data. Attempt writes its audit row in the transaction that reads.
type ReviewStore interface {
	Queue(ctx context.Context) (ReviewQueue, error)
	// Attempt returns ErrNotFound for an unknown id.
	Attempt(ctx context.Context, op Operator, id string) (ReviewAttempt, error)
	SpendReader
	ReviewActions
}

// PGReview is the ReviewStore over a pgx pool connected as dojo_admin.
type PGReview struct{ Pool *pgxpool.Pool }

const queueSQL = `SELECT ea.id::text, r.title, coalesce(ea.variant_id, ''), ea.submitted_at,
	extract(epoch FROM now() - ea.submitted_at)::bigint,
	(SELECT count(*) FROM exam_item_results i WHERE i.attempt_id = ea.id AND coalesce(i.override_passed, i.passed)),
	coalesce(jsonb_array_length(ea.def_snapshot -> 'items'), 0)
	FROM exam_attempts ea JOIN roles r ON r.id = ea.role_id
	WHERE ea.state = 'grade_pending' ORDER BY ea.submitted_at, ea.id`

const appealsSQL = `SELECT ea.id::text, r.title, ea.published_at, extract(epoch FROM now() - ap.created_at)::bigint, ap.reason
	FROM exam_appeals ap JOIN exam_attempts ea ON ea.id = ap.attempt_id JOIN roles r ON r.id = ea.role_id
	WHERE ap.state = 'open' ORDER BY ap.created_at, ap.id`

// Queue implements ReviewStore.
func (s PGReview) Queue(ctx context.Context) (ReviewQueue, error) {
	var q ReviewQueue
	rows, err := s.Pool.Query(ctx, queueSQL)
	if err != nil {
		return q, err
	}
	for rows.Next() {
		var a QueueAttempt
		if err := rows.Scan(&a.ID, &a.Role, &a.Variant, &a.Submitted, &a.WaitingS, &a.Passed, &a.Total); err != nil {
			rows.Close()
			return q, err
		}
		q.Passes = append(q.Passes, a)
	}
	if err := rows.Err(); err != nil {
		return q, err
	}
	rows, err = s.Pool.Query(ctx, appealsSQL)
	if err != nil {
		return q, err
	}
	defer rows.Close()
	for rows.Next() {
		var a QueueAppeal
		if err := rows.Scan(&a.AttemptID, &a.Role, &a.Published, &a.WaitingS, &a.Reason); err != nil {
			return q, err
		}
		a.Reason = firstRunes(a.Reason, appealReasonShown)
		q.Appeals = append(q.Appeals, a)
	}
	return q, rows.Err()
}

func firstRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "..."
	}
	return s
}

type snapshot struct {
	PassItems int `json:"pass_items"`
	Items     []struct{ Code, Kind, Part, Title string }
	Variant   struct {
		Parts map[string]struct{ Body string }
	}
}

// Attempt implements ReviewStore. The audit row names the attempt only.
func (s PGReview) Attempt(ctx context.Context, op Operator, id string) (ReviewAttempt, error) {
	if !uuidShape.MatchString(id) {
		return ReviewAttempt{}, ErrNotFound
	}
	var a ReviewAttempt
	err := WithAudit(ctx, s.Pool, op, AuditEntry{Action: ReviewViewAction, TargetType: "exam_attempt", TargetID: id}, func(tx pgx.Tx) error {
		var snap []byte
		var factor float64
		var usedS *int64
		err := tx.QueryRow(ctx, `SELECT ea.id::text, ea.learner_id::text, l.username, r.title, coalesce(ea.variant_id, ''), ea.state,
			ea.submitted_at, extract(epoch FROM ea.submitted_at - ea.started_at)::bigint - ea.paused_s, ea.time_factor::float8,
			coalesce(ea.def_snapshot, '{}'::jsonb),
			EXISTS (SELECT 1 FROM admin_audit au WHERE au.action = 'exam.publish' AND au.target_type = 'exam_attempt'
				AND au.target_id = ea.id::text AND au.operator_id = $2::uuid)
			FROM exam_attempts ea JOIN learners l ON l.id = ea.learner_id JOIN roles r ON r.id = ea.role_id
			WHERE ea.id = $1::uuid`, id, op.ID).
			Scan(&a.ID, &a.LearnerID, &a.Username, &a.Role, &a.Variant, &a.State, &a.Submitted, &usedS, &factor, &snap, &a.YouPublished)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if usedS != nil {
			a.UsedS = *usedS
		}
		a.ExtraTime = factor > 1
		return a.load(ctx, tx, snap)
	})
	return a, err
}

func (a *ReviewAttempt) load(ctx context.Context, tx pgx.Tx, raw []byte) error {
	var snap snapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return err
	}
	type result struct {
		passed                      bool
		rubric                      []byte
		summary, internal, by, note string
		override                    *bool
	}
	results := map[string]result{}
	form := reviewForm{State: a.State, Items: map[string]formItem{}}
	rows, err := tx.Query(ctx, `SELECT i.item_code, i.passed, i.rubric_result, i.learner_summary, i.internal_output,
		i.override_passed, coalesce(o.github_login, ''), coalesce(i.override_note, '')
		FROM exam_item_results i LEFT JOIN operators o ON o.id = i.overridden_by WHERE i.attempt_id = $1::uuid`, a.ID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var code string
		var r result
		if err := rows.Scan(&code, &r.passed, &r.rubric, &r.summary, &r.internal, &r.override, &r.by, &r.note); err != nil {
			rows.Close()
			return err
		}
		results[code] = r
		form.Items[code] = formItem{Passed: r.passed, Override: r.override}
		if r.override != nil {
			form.Items[code] = formItem{Passed: *r.override, Override: r.override}
		}
	}
	rows.Close()
	if rows.Err() != nil {
		return rows.Err()
	}
	fb, err := json.Marshal(form)
	if err != nil {
		return err
	}
	a.Form, a.PassItems = string(fb), snap.PassItems
	answers := map[string]string{}
	if err := collect(ctx, tx, `SELECT item_code, body FROM exam_artifacts WHERE attempt_id = $1::uuid`, a.ID, func(r pgx.Rows) error {
		var code, body string
		err := r.Scan(&code, &body)
		answers[code] = body
		return err
	}); err != nil {
		return err
	}
	for _, it := range snap.Items {
		item := ReviewItem{Code: it.Code, Title: it.Title, Kind: it.Kind}
		if r, ok := results[it.Code]; ok {
			item.Scored, item.Passed, item.Summary, item.Override, item.OverrideBy, item.Note = true, r.passed, r.summary, r.override, r.by, r.note
			if it.Kind == "rubric" {
				var rr struct{ Criteria []Criterion }
				_ = json.Unmarshal(r.rubric, &rr)
				item.Criteria = rr.Criteria
				item.Unreadable = len(rr.Criteria) == 0
			} else {
				item.Checks = parseChecks(r.internal)
				item.Unreadable = strings.TrimSpace(r.internal) != "" && len(item.Checks) == 0
			}
		}
		if it.Kind == "rubric" {
			item.Message, item.Answer = snap.Variant.Parts[it.Part].Body, answers[it.Code]
		}
		a.Items = append(a.Items, item)
	}
	if err := collect(ctx, tx, `SELECT question, answer FROM exam_defense WHERE attempt_id = $1::uuid ORDER BY position`, a.ID, func(r pgx.Rows) error {
		var d DefendAnswer
		err := r.Scan(&d.Question, &d.Answer)
		a.Defend = append(a.Defend, d)
		return err
	}); err != nil {
		return err
	}
	err = tx.QueryRow(ctx, `SELECT id::text, reason, state FROM exam_appeals WHERE attempt_id = $1::uuid`, a.ID).Scan(&a.AppealID, &a.AppealReason, &a.AppealState)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	return err
}

func collect(ctx context.Context, tx pgx.Tx, sql, id string, each func(pgx.Rows) error) error {
	rows, err := tx.Query(ctx, sql, id)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := each(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// parseChecks reads one JSON check per line and skips a line that is not one.
func parseChecks(out string) []Check {
	var checks []Check
	for _, ln := range strings.Split(out, "\n") {
		var c Check
		if json.Unmarshal([]byte(ln), &c) == nil && c.ID != "" {
			checks = append(checks, c)
		}
	}
	return checks
}

// Waiting and the other helpers print the values as the pages show them.
func (a QueueAttempt) Waiting() string { return duration(a.WaitingS) }
func (a QueueAttempt) At() string      { return stamp(a.Submitted) }
func (a QueueAppeal) Waiting() string  { return duration(a.WaitingS) }
func (a QueueAppeal) At() string {
	if a.Published == nil {
		return "-"
	}
	return stamp(*a.Published)
}
func (a ReviewAttempt) SubmittedAt() string {
	if a.Submitted == nil {
		return "-"
	}
	return stamp(*a.Submitted)
}
func (a ReviewAttempt) Used() string { return duration(a.UsedS) }

// Effective is the item's result with the operator's decision applied.
func (i ReviewItem) Effective() bool {
	if i.Override != nil {
		return *i.Override
	}
	return i.Passed
}

// CanOverride is true while the attempt waits for a person.
func (a ReviewAttempt) CanOverride() bool { return a.State == "grade_pending" || a.State == "appealed" }

// CanPublish is true for a waiting pass whose every item has a result.
func (a ReviewAttempt) CanPublish() bool {
	if a.State != "grade_pending" || a.PassItems < 1 || len(a.Items) == 0 {
		return false
	}
	for _, it := range a.Items {
		if !it.Scored {
			return false
		}
	}
	return true
}

// CanResolve is true for an open appeal on an appealed attempt.
func (a ReviewAttempt) CanResolve() bool {
	return a.State == "appealed" && a.AppealState == "open" && a.AppealID != ""
}

// PublishLabel names the result the effective items give.
func (a ReviewAttempt) PublishLabel() string {
	n := 0
	for _, it := range a.Items {
		if it.Effective() {
			n++
		}
	}
	if n >= a.PassItems {
		return "Publish: pass"
	}
	return "Publish: not yet"
}

// OverrideLabel is the operator's decision as the page prints it.
func (i ReviewItem) OverrideLabel() string {
	if i.Override != nil && *i.Override {
		return "Passed"
	}
	return "Not yet"
}

// HasOverride is true when an operator decided this item.
func (i ReviewItem) HasOverride() bool { return i.Override != nil }

var queuePage = template.Must(template.New("queue").Parse(layoutTemplates + spendTemplate + `{{template "head" .}}
<h1>Review queue</h1>{{template "spend" .}}
<section class="card" aria-labelledby="passes"><h2 id="passes">Passes to confirm</h2>
{{if .Q.Passes}}<div class="table-wrap" role="region" aria-label="Passes to confirm" tabindex="0"><table><caption>Oldest first. Times are UTC.</caption>
<thead><tr><th scope="col">Role</th><th scope="col">Work day</th><th scope="col">Submitted</th><th scope="col">Waiting for</th><th scope="col">Items passed</th><th scope="col">Open</th></tr></thead>
<tbody>{{range .Q.Passes}}<tr><td>{{.Role}}</td><td>{{if .Variant}}{{.Variant}}{{else}}-{{end}}</td><td>{{.At}}</td><td>{{.Waiting}}</td><td>{{.Passed}} of {{.Total}}</td><td><a href="/review/attempts/{{.ID}}">Review</a></td></tr>
{{end}}</tbody></table></div>{{else}}<p>No passes are waiting.</p>{{end}}</section>
<section class="card" aria-labelledby="appeals"><h2 id="appeals">Appeals</h2>
{{if .Q.Appeals}}<div class="table-wrap" role="region" aria-label="Appeals" tabindex="0"><table><caption>Oldest first. Times are UTC.</caption>
<thead><tr><th scope="col">Role</th><th scope="col">Published</th><th scope="col">Waiting for</th><th scope="col">Reason</th><th scope="col">Open</th></tr></thead>
<tbody>{{range .Q.Appeals}}<tr><td>{{.Role}}</td><td>{{.At}}</td><td>{{.Waiting}}</td><td>{{.Reason}}</td><td><a href="/review/attempts/{{.AttemptID}}">Review</a></td></tr>
{{end}}</tbody></table></div>{{else}}<p>No appeals are open.</p>{{end}}</section>
{{template "foot" .}}`))

var reviewPage = template.Must(template.New("review").Parse(layoutTemplates + `{{template "head" .}}
<p class="back"><a href="/review">Back to the queue</a></p>
<h1>{{.A.Role}}</h1>
<section class="card" aria-labelledby="attempt"><h2 id="attempt">The attempt</h2>
<dl><dt>Learner</dt><dd><a href="/learners/{{.A.LearnerID}}">@{{.A.Username}}</a></dd>
<dt>Work day</dt><dd>{{if .A.Variant}}{{.A.Variant}}{{else}}-{{end}}</dd>
<dt>State</dt><dd>{{.A.State}}</dd>
<dt>Submitted</dt><dd>{{.A.SubmittedAt}}</dd>
<dt>Time used</dt><dd>{{.A.Used}}</dd>
<dt>Extra time</dt><dd>{{if .A.ExtraTime}}Yes{{else}}No{{end}}</dd></dl>
{{if .A.YouPublished}}<p class="note">You published this result.</p>{{end}}</section>
{{range .A.Items}}<section class="card" aria-labelledby="item-{{.Code}}"><h2 id="item-{{.Code}}">{{.Title}}</h2>
{{if .Scored}}<p>Scored: {{if .Passed}}<span class="pill pill-ok">Passed</span>{{else}}<span class="pill pill-bad">Not yet</span>{{end}}</p>
{{if .HasOverride}}<p>Overridden to {{.OverrideLabel}} by {{.OverrideBy}}: {{.Note}}</p>{{end}}
<p>Learner summary: {{.Summary}}</p>{{else}}<p>Not scored yet.</p>{{end}}
{{if eq .Kind "rubric"}}<h3>The message</h3><p>{{.Message}}</p>
<h3>Answer</h3><p class="hint">Written by the learner</p><pre class="learner">{{.Answer}}</pre>
{{if .Criteria}}<div class="table-wrap" role="region" aria-label="Criteria" tabindex="0"><table><caption>Criteria</caption>
<thead><tr><th scope="col">Criterion</th><th scope="col">Required</th><th scope="col">Met</th><th scope="col">Evidence</th></tr></thead>
<tbody>{{range .Criteria}}<tr><td>{{.Text}}</td><td>{{if .Required}}Yes{{else}}No{{end}}</td><td>{{if .Met}}Yes{{else}}No{{end}}</td><td>{{if .Evidence}}{{.Evidence}}{{else}}-{{end}}</td></tr>
{{end}}</tbody></table></div>{{end}}
{{if .Unreadable}}<p class="note">The stored result could not be read.</p>{{end}}
{{else}}{{if .Unreadable}}<p class="note">The stored result could not be read.</p>{{end}}{{if .Checks}}<div class="table-wrap" role="region" aria-label="Machine checks" tabindex="0"><table><caption>Machine checks</caption>
<thead><tr><th scope="col">Check</th><th scope="col">Result</th><th scope="col">Reason</th></tr></thead>
<tbody>{{range .Checks}}<tr><td>{{.Label}}</td><td>{{if .Passed}}Passed{{else}}Failed{{end}}</td><td>{{if .Reason}}{{.Reason}}{{else}}-{{end}}</td></tr>
{{end}}</tbody></table></div>{{end}}{{end}}
{{if and $.A.CanOverride .Scored}}<form class="stack" method="post" action="/review/attempts/{{$.A.ID}}/items/{{.Code}}">
<input type="hidden" name="csrf_token" value="{{$.CSRF}}"><input type="hidden" name="expected" value="{{$.A.Form}}">
<fieldset><legend>Your decision</legend>
<label><input type="radio" name="passed" value="true" required> Passed</label>
<label><input type="radio" name="passed" value="false"> Not yet</label>
<label><input type="radio" name="passed" value="clear"> Clear my decision</label></fieldset>
<div class="field"><label for="note-{{.Code}}">Note (required for Passed and Not yet, kept in the audit log)</label>
<textarea id="note-{{.Code}}" name="note" rows="3" cols="60" maxlength="1000"></textarea>
<span class="hint">1 to 1,000 characters. Do not put personal data in the note.</span></div>
<button class="btn" type="submit">Save decision</button></form>{{end}}</section>
{{end}}
{{if .A.CanPublish}}<section class="card" aria-labelledby="publish"><h2 id="publish">Publish</h2>
<form class="stack" method="post" action="/review/attempts/{{.A.ID}}/publish">
<input type="hidden" name="csrf_token" value="{{.CSRF}}"><input type="hidden" name="expected" value="{{.A.Form}}">
<button class="btn" type="submit">{{.A.PublishLabel}}</button></form></section>{{end}}
{{if .A.Defend}}<section class="card" aria-labelledby="defend"><h2 id="defend">Defend answers</h2>
<p class="hint">Feedback only. Never scored. Written by the learner.</p>
{{range .A.Defend}}<h3>{{.Question}}</h3><pre class="learner">{{.Answer}}</pre>
{{end}}</section>{{end}}
{{if .A.AppealReason}}<section class="card" aria-labelledby="appeal"><h2 id="appeal">Appeal</h2>
<p>State: {{.A.AppealState}}</p>
<p class="hint">Written by the learner</p><pre class="learner">{{.A.AppealReason}}</pre>
{{if .A.CanResolve}}<form class="stack" method="post" action="/review/appeals/{{.A.AppealID}}">
<input type="hidden" name="csrf_token" value="{{.CSRF}}"><input type="hidden" name="expected" value="{{.A.Form}}">
<fieldset><legend>Decision</legend>
<label><input type="radio" name="decision" value="upheld" required> Upheld: the result stands</label>
<label><input type="radio" name="decision" value="overturned"> Overturned: the attempt passes</label></fieldset>
<div class="field"><label for="appeal-note">Note (the learner reads this note)</label>
<textarea id="appeal-note" name="note" rows="4" cols="60" maxlength="1000" required></textarea>
<span class="hint">1 to 1,000 characters. An overturn voids every later attempt of this learner and role.</span></div>
<button class="btn btn-danger" type="submit">Resolve appeal</button></form>{{end}}</section>{{end}}
{{template "foot" .}}`))

type reviewUI struct{ Review ReviewStore }

func (u *reviewUI) queue(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), lookupTimeout)
	defer cancel()
	q, err := u.Review.Queue(ctx)
	if err != nil {
		slog.Error("review queue failed", "error", oneLine(err))
		http.Error(w, "lookup failed", http.StatusInternalServerError)
		return
	}
	render(w, http.StatusOK, queuePage, map[string]any{"Title": "Review queue", "CSRF": csrfFrom(r.Context()), "Q": q, "Spend": spendFor(ctx, r, u.Review)})
}

func (u *reviewUI) attempt(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), lookupTimeout)
	defer cancel()
	a, err := u.Review.Attempt(ctx, operatorFrom(r.Context()), r.PathValue("id"))
	switch {
	case errors.Is(err, ErrNotFound):
		http.NotFound(w, r)
	case err != nil:
		slog.Error("review attempt failed", "error", oneLine(err))
		http.Error(w, "lookup failed", http.StatusInternalServerError)
	default:
		render(w, http.StatusOK, reviewPage, map[string]any{"Title": "Review attempt", "CSRF": csrfFrom(r.Context()), "A": a})
	}
}
