package admin

import (
	"context"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kibanyadev/dojo/internal/flags"
)

// FlagAction is the admin_audit action of an A3 change; the target type is flagTarget.
const (
	FlagAction    = "flag.set"
	flagTarget    = "flag"
	maxFlagReason = 500
	flagsTitle    = "System switches"
)

var (
	// ErrFlagUnchanged means the new value is the value the flag already has: nothing was written.
	ErrFlagUnchanged = errors.New("flag already has that value")
	errFlagReason    = errors.New("a reason of 1 to 500 characters is required")
)

// FlagStaleError means the flag no longer holds the value the form was drawn from.
type FlagStaleError struct{ Current string }

func (e *FlagStaleError) Error() string { return "flag changed since the form was drawn" }

// FlagChange is the last audited change of a flag.
type FlagChange struct {
	At       time.Time
	Operator string
	Reason   string
}

// FlagRow is one system_flags row. Def is nil for a key outside the registry (read-only).
type FlagRow struct {
	Key  string
	Raw  string
	Def  *flags.Def
	Last *FlagChange
}

// FlagStore is the A3 data. Set writes the value and its audit row in one transaction.
type FlagStore interface {
	SpendReader
	// List returns every row, registry keys first in registry order, with the last audited change.
	List(ctx context.Context) ([]FlagRow, error)
	// Get returns one row, or ErrNotFound.
	Get(ctx context.Context, key string) (FlagRow, error)
	// Set changes key to val when it still holds expected. Refusals write nothing: ErrNotFound,
	// flags.ErrNotEditable, errFlagReason, *FlagStaleError, ErrFlagUnchanged and the flags
	// bounds and cap errors.
	Set(ctx context.Context, op Operator, key string, val flags.Value, expected, reason string) error
	// Teardown counts the kept-evidence rows an operator should look at (R82).
	Teardown(ctx context.Context) (TeardownCounts, error)
}

// TeardownCounts is A3's view of teardown_jobs: open rows with five or more tries, and open rows detached more than
// 21 days ago that are not due (an attempt waiting in review or appeal).
type TeardownCounts struct{ Stuck, Waiting int }

// Teardown implements FlagStore. The not-due test is the due rule of the teardown worker's lease without its timing.
func (s PGFlags) Teardown(ctx context.Context) (TeardownCounts, error) {
	var c TeardownCounts
	err := s.Pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE tj.tries >= 5),
		count(*) FILTER (WHERE tj.detached_at < now() - interval '21 days' AND NOT (tj.attempt_id IS NULL OR ea.state IN ('voided', 'lost')
			OR (ea.state = 'published' AND ea.published_at + interval '7 days 1 hour' <= now()
				AND NOT EXISTS (SELECT 1 FROM exam_appeals ap WHERE ap.attempt_id = ea.id AND ap.state = 'open'))))
		FROM teardown_jobs tj LEFT JOIN exam_attempts ea ON ea.id = tj.attempt_id WHERE tj.done_at IS NULL`).Scan(&c.Stuck, &c.Waiting)
	return c, err
}

// PGFlags is the FlagStore over a pgx pool connected as dojo_admin.
type PGFlags struct{ Pool *pgxpool.Pool }

const flagSelect = `SELECT f.key, f.value::text, a.at, coalesce(a.operator_login, ''), coalesce(a.reason, '')
FROM system_flags f LEFT JOIN LATERAL (SELECT at, operator_login, reason FROM admin_audit
  WHERE action = 'flag.set' AND target_type = 'flag' AND target_id = f.key ORDER BY at DESC, id DESC LIMIT 1) a ON true`

func scanFlag(row pgx.Row) (FlagRow, error) {
	var r FlagRow
	var at *time.Time
	var op, reason string
	if err := row.Scan(&r.Key, &r.Raw, &at, &op, &reason); err != nil {
		return FlagRow{}, err
	}
	if d, ok := flags.Lookup(r.Key); ok {
		r.Def = &d
	}
	if at != nil {
		r.Last = &FlagChange{At: *at, Operator: op, Reason: reason}
	}
	return r, nil
}

// List implements FlagStore.
func (s PGFlags) List(ctx context.Context) ([]FlagRow, error) {
	rows, err := s.Pool.Query(ctx, flagSelect+` ORDER BY f.key`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FlagRow
	for rows.Next() {
		r, err := scanFlag(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	order := map[string]int{}
	for i, d := range flags.All() {
		order[d.Key] = i + 1
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := order[out[i].Key], order[out[j].Key]
		if a == 0 || b == 0 {
			return a != 0 && b == 0
		}
		return a < b
	})
	return out, nil
}

// Get implements FlagStore.
func (s PGFlags) Get(ctx context.Context, key string) (FlagRow, error) {
	r, err := scanFlag(s.Pool.QueryRow(ctx, flagSelect+` WHERE f.key = $1`, key))
	if errors.Is(err, pgx.ErrNoRows) {
		return FlagRow{}, ErrNotFound
	}
	return r, err
}

// sameStored reports whether the stored text is the value expected names. A stored value that is
// not valid for its key (only the owner can write one) is compared as text, so it can still be fixed.
func sameStored(key, expected, stored string) bool {
	if v, ok := flags.Decode(key, []byte(expected)); ok {
		return v.Same([]byte(stored))
	}
	return strings.TrimSpace(expected) == strings.TrimSpace(stored)
}

func scalar(key, text string) any {
	if v, ok := flags.Decode(key, []byte(text)); ok {
		if v.Kind == flags.KindBool {
			return v.Bool
		}
		return v.Int
	}
	return strings.TrimSpace(text)
}

// Set implements FlagStore. The rows are locked in key order, so two changes to the cap pair cannot
// each pass the soft <= hard check against the other's old value.
func (s PGFlags) Set(ctx context.Context, op Operator, key string, val flags.Value, expected, reason string) error {
	reason = strings.TrimSpace(reason)
	if reason == "" || utf8.RuneCountInString(reason) > maxFlagReason {
		return errFlagReason
	}
	d, ok := flags.Lookup(key)
	if !ok {
		return flags.ErrNotEditable
	}
	if val.Kind != d.Kind {
		return flags.ErrInvalid
	}
	if sameStored(key, expected, string(val.JSON())) {
		cur, err := s.Get(ctx, key)
		if err != nil {
			return err
		}
		if sameStored(key, expected, cur.Raw) {
			return ErrFlagUnchanged
		}
		return &FlagStaleError{Current: strings.TrimSpace(cur.Raw)}
	}
	keys := flags.LinkedKeys(key)
	if keys == nil {
		keys = []string{key}
	}
	entry := AuditEntry{Action: FlagAction, TargetType: flagTarget, TargetID: key, Reason: reason,
		Before: map[string]any{"value": scalar(key, expected)}, After: map[string]any{"value": scalar(key, string(val.JSON()))}}
	return WithAudit(ctx, s.Pool, op, entry, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT key, value::text FROM system_flags WHERE key = ANY($1) ORDER BY key FOR UPDATE`, keys)
		if err != nil {
			return err
		}
		cur := map[string]string{}
		for rows.Next() {
			var k, v string
			if err := rows.Scan(&k, &v); err != nil {
				rows.Close()
				return err
			}
			cur[k] = v
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		stored, ok := cur[key]
		if !ok {
			return ErrNotFound
		}
		if !sameStored(key, expected, stored) {
			return &FlagStaleError{Current: strings.TrimSpace(stored)}
		}
		// A missing or malformed partner imposes no limit; the form still bounds the value.
		partner := func(k string) (int, bool) {
			v, ok := flags.Decode(k, []byte(cur[k]))
			return v.Int, ok && v.Kind == flags.KindInt
		}
		if key == "supporter_soft_cap_h" || key == "supporter_hard_cap_h" {
			soft, hard := 1, flags.MaxHours
			if v, ok := partner("supporter_soft_cap_h"); ok {
				soft = v
			}
			if v, ok := partner("supporter_hard_cap_h"); ok {
				hard = v
			}
			if err := flags.CheckCaps(key, val.Int, soft, hard); err != nil {
				return err
			}
		} else if err := flags.CheckLimits(key, val.Int, partner); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE system_flags SET value = $2::jsonb, updated_at = now() WHERE key = $1`, key, string(val.JSON()))
		return err
	})
}

// flagsUI serves the A3 pages.
type flagsUI struct{ Flags FlagStore }

func (r FlagRow) lastText() string {
	if r.Last == nil {
		return "No change recorded."
	}
	t := r.Last.Operator + ", " + stamp(r.Last.At)
	if r.Last.Reason != "" {
		t += ": " + r.Last.Reason
	}
	return t
}

type flagListRow struct {
	Key, Value, Effect, Last string
	Editable                 bool
}

var flagsPage = template.Must(template.New("flags").Parse(layoutTemplates + spendTemplate + `{{template "head" .}}
<h1>System switches</h1>
{{if .Notice}}<p class="note" role="status">{{.Notice}}</p>{{end}}{{template "spend" .}}
<p class="hint">Every change needs a reason and is logged. Keys not listed as editable arrive with their milestone.</p>
<table class="card"><thead><tr><th scope="col">Switch</th><th scope="col">Value</th><th scope="col">What it does</th><th scope="col">Last change</th><th scope="col">Action</th></tr></thead><tbody>
{{range .Rows}}<tr><th scope="row"><code>{{.Key}}</code></th><td><code>{{.Value}}</code></td><td>{{.Effect}}</td><td>{{.Last}}</td>
<td>{{if .Editable}}<a class="btn" href="/flags/{{.Key}}">Change</a>{{else}}Not editable here{{end}}</td></tr>
{{end}}</tbody></table>
<section class="card" aria-labelledby="evidence"><h2 id="evidence">Kept evidence</h2>
<p>{{.Teardown.Stuck}} disks with 5 or more failed deletions.</p>
<p>{{.Teardown.Waiting}} disks kept for more than 21 days that are not due (an attempt waiting in review or appeal).</p></section>
{{template "foot" .}}`))

var flagFormPage = template.Must(template.New("flag").Parse(layoutTemplates + `{{template "head" .}}
<p class="back"><a href="/flags">Back to system switches</a></p>
<h1>Change <code>{{.Key}}</code></h1>
{{if .Error}}<p class="alert" role="alert">{{.Error}}</p>{{end}}
<section class="card" aria-labelledby="now"><h2 id="now">Now</h2>
<p>Current value: <code>{{.Current}}</code></p><p class="hint">{{.Effect}}</p><p class="hint">Last change: {{.Last}}</p></section>
<form class="card stack" method="post" action="/flags/{{.Key}}">
<input type="hidden" name="csrf_token" value="{{.CSRF}}"><input type="hidden" name="expected" value="{{.Expected}}">
{{if .Bool}}<div class="field"><input type="hidden" name="value" value="false">
<label><input type="checkbox" name="value" value="true"{{if .On}} checked{{end}}> On</label></div>
{{else}}<div class="field"><label for="value">New value ({{.Min}} to {{.Max}})</label>
<input id="value" type="number" name="value" min="{{.Min}}" max="{{.Max}}" step="1" value="{{.Value}}" required></div>
{{end}}<div class="field"><label for="reason">Reason (required, kept in the audit log)</label>
<textarea id="reason" name="reason" rows="3" cols="60" maxlength="500" required>{{.Reason}}</textarea></div>
<div class="row"><a class="btn" href="/flags">Cancel</a><button class="btn btn-primary" type="submit">Change</button></div>
</form>
{{template "foot" .}}`))

type flagForm struct {
	Title, CSRF, Key, Effect, Current, Last, Expected, Value, Reason, Error string
	Min, Max                                                                int
	Bool, On                                                                bool
}

func newFlagForm(r *http.Request, row FlagRow) flagForm {
	f := flagForm{Title: flagsTitle, CSRF: csrfFrom(r.Context()), Key: row.Key, Effect: row.Def.Effect, Current: strings.TrimSpace(row.Raw),
		Last: row.lastText(), Expected: strings.TrimSpace(row.Raw), Min: row.Def.Min, Max: row.Def.Max, Bool: row.Def.Kind == flags.KindBool}
	f.Value, f.On = f.Current, f.Current == "true"
	return f
}

func (u *flagsUI) list(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), lookupTimeout)
	defer cancel()
	rows, err := u.Flags.List(ctx)
	if err != nil {
		slog.Error("flag list failed", "route", r.Pattern, "error", oneLine(err))
		http.Error(w, "lookup failed", http.StatusInternalServerError)
		return
	}
	out := make([]flagListRow, 0, len(rows))
	for _, row := range rows {
		lr := flagListRow{Key: row.Key, Value: strings.TrimSpace(row.Raw), Last: row.lastText(), Editable: row.Def != nil}
		if row.Def != nil {
			lr.Effect = row.Def.Effect
		}
		out = append(out, lr)
	}
	counts, err := u.Flags.Teardown(ctx)
	if err != nil {
		slog.Error("teardown counts failed", "route", r.Pattern, "error", oneLine(err))
		http.Error(w, "lookup failed", http.StatusInternalServerError)
		return
	}
	data := map[string]any{"Title": flagsTitle, "CSRF": csrfFrom(r.Context()), "Rows": out, "Teardown": counts, "Spend": spendFor(ctx, r, u.Flags)}
	q := r.URL.Query()
	if v, err := flags.Parse(q.Get("changed"), q.Get("to")); err == nil {
		data["Notice"] = fmt.Sprintf("Changed %s to %s.", q.Get("changed"), v.JSON())
	}
	render(w, http.StatusOK, flagsPage, data)
}

// row loads the key's row for a form; a key outside the registry is refused with 403.
func (u *flagsUI) row(w http.ResponseWriter, r *http.Request) (FlagRow, bool) {
	ctx, cancel := context.WithTimeout(r.Context(), lookupTimeout)
	defer cancel()
	row, err := u.Flags.Get(ctx, r.PathValue("key"))
	switch {
	case errors.Is(err, ErrNotFound):
		http.NotFound(w, r)
	case err != nil:
		slog.Error("flag lookup failed", "route", r.Pattern, "error", oneLine(err))
		http.Error(w, "lookup failed", http.StatusInternalServerError)
	case row.Def == nil:
		http.Error(w, "Not editable here", http.StatusForbidden)
	default:
		return row, true
	}
	return FlagRow{}, false
}

func (u *flagsUI) form(w http.ResponseWriter, r *http.Request) {
	if row, ok := u.row(w, r); ok {
		render(w, http.StatusOK, flagFormPage, newFlagForm(r, row))
	}
}

// parseFlagForm reads the posted fields; a boolean's last `value` wins, so an unchecked box (the
// hidden "false") is a deliberate off and a request with no value at all is invalid.
func parseFlagForm(r *http.Request, key string) (val flags.Value, input, expected, reason string, err error) {
	if err = r.ParseForm(); err != nil {
		return
	}
	if v := r.PostForm["value"]; len(v) > 0 {
		input = v[len(v)-1]
	}
	expected, reason = r.PostForm.Get("expected"), strings.TrimSpace(r.PostForm.Get("reason"))
	val, err = flags.Parse(key, input)
	return
}

func (u *flagsUI) act(w http.ResponseWriter, r *http.Request) {
	row, ok := u.row(w, r)
	if !ok {
		return
	}
	val, input, expected, reason, err := parseFlagForm(r, row.Key)
	d := newFlagForm(r, row)
	d.Value, d.On, d.Reason, d.Expected = input, input == "true", reason, expected
	status := http.StatusBadRequest
	switch {
	case reason == "":
		d.Error = "Write a reason."
	case utf8.RuneCountInString(reason) > maxFlagReason:
		d.Error = "The reason is too long (500 characters at most)."
	case errors.Is(err, flags.ErrOutOfRange):
		d.Error = err.Error()
	case err != nil && row.Def.Kind == flags.KindBool:
		d.Error = "Choose on or off."
	case err != nil:
		d.Error = "Enter a whole number, digits only."
	default:
		err = u.Flags.Set(r.Context(), operatorFrom(r.Context()), row.Key, val, expected, reason)
		var stale *FlagStaleError
		switch {
		case err == nil:
			http.Redirect(w, r, "/flags?changed="+row.Key+"&to="+string(val.JSON()), http.StatusSeeOther)
			return
		case errors.As(err, &stale):
			status, d.Error, d.Expected = http.StatusConflict, "Someone changed this flag since you opened it. It is now "+stale.Current+".", stale.Current
			d.Current = stale.Current
		case errors.Is(err, ErrFlagUnchanged):
			d.Error = "That is already the value. Nothing was changed."
		case errors.Is(err, flags.ErrCapOrder):
			d.Error = err.Error()
		case errors.Is(err, ErrNotFound):
			http.NotFound(w, r)
			return
		default:
			slog.Error("flag change failed", "route", r.Pattern, "error", oneLine(err))
			http.Error(w, "change failed", http.StatusInternalServerError)
			return
		}
	}
	render(w, status, flagFormPage, d)
}
