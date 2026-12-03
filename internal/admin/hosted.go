package admin

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
)

// allowanceShape is the free_hosted_h value the API accepts; anything else reads as 0 (design 3.12, R34).
var allowanceShape = regexp.MustCompile(`^[0-9]{1,4}$`)

// HostedHours is a learner's hosted time in the current UTC month (design 3.12, R33 to R35).
type HostedHours struct {
	UsedSeconds      int64
	AllowanceSeconds int64
	Sessions         int
	MonthStart       time.Time
}

// MachineView is the learner's current hosted machine, if any.
type MachineView struct {
	Kind      string
	State     string
	Ticket    string
	StartedAt time.Time
	ExpiresAt *time.Time
}

// parseAllowance turns the free_hosted_h flag into seconds; missing or malformed is 0.
func parseAllowance(raw *string) int64 {
	if raw == nil || !allowanceShape.MatchString(*raw) {
		return 0
	}
	h, err := strconv.ParseInt(*raw, 10, 64)
	if err != nil {
		return 0
	}
	return h * 3600
}

// duration prints seconds as the page shows them: "2 h 5 min", "35 min", "less than 1 min".
func duration(sec int64) string {
	if sec <= 0 {
		return "0 min"
	}
	h, m := sec/3600, sec%3600/60
	switch {
	case h > 0 && m > 0:
		return fmt.Sprintf("%d h %d min", h, m)
	case h > 0:
		return fmt.Sprintf("%d h", h)
	case m > 0:
		return fmt.Sprintf("%d min", m)
	}
	return "less than 1 min"
}

// Used is the month's hosted time as the page prints it.
func (h HostedHours) Used() string { return duration(h.UsedSeconds) }

// Allowance is the monthly free allowance as the page prints it.
func (h HostedHours) Allowance() string { return duration(h.AllowanceSeconds) }

// Left is what remains of the allowance; never negative.
func (h HostedHours) Left() string { return duration(h.AllowanceSeconds - h.UsedSeconds) }

// Resets is the first day of the next UTC month, when the allowance starts over.
func (h HostedHours) Resets() string { return h.MonthStart.AddDate(0, 1, 0).UTC().Format("2 Jan 2006") }

// Month is the month the hours belong to, for example "December 2026".
func (h HostedHours) Month() string { return h.MonthStart.UTC().Format("January 2006") }

var machineStates = map[string]string{
	"creating": "Being created", "queued": "Waiting in line", "preparing": "Getting ready",
	"ready": "Ready, learner not connected yet", "running": "In use", "paused": "Paused",
	"stopping": "Shutting down", "checking": "Being checked",
}

// StateLabel is the machine state in plain words.
func (m MachineView) StateLabel() string {
	if s, ok := machineStates[m.State]; ok {
		return s
	}
	return m.State
}

// KindLabel is what the machine is for.
func (m MachineView) KindLabel() string {
	if m.Kind == "exam" {
		return "Exam machine"
	}
	return "Practice lab"
}

// Started is the row's creation time as the page prints it.
func (m MachineView) Started() string { return stamp(m.StartedAt) }

// Expires is the machine's deadline as the page prints it, or a dash.
func (m MachineView) Expires() string {
	if m.ExpiresAt == nil {
		return "-"
	}
	return stamp(*m.ExpiresAt)
}

// hosted reads the learner's month and current machine inside the view's transaction.
func hosted(ctx context.Context, tx pgx.Tx, v *LearnerView) error {
	var flag *string
	err := tx.QueryRow(ctx, `SELECT value #>> '{}' FROM system_flags WHERE key = 'free_hosted_h' AND jsonb_typeof(value) = 'number'`).Scan(&flag)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	h := HostedHours{AllowanceSeconds: parseAllowance(flag)}
	err = tx.QueryRow(ctx, `SELECT m, count(hs.id),
			coalesce(sum(coalesce(hs.seconds, greatest(0, extract(epoch FROM clock_timestamp() - hs.started_at))::int)), 0)::bigint
		FROM (SELECT date_trunc('month', now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC' AS m) mo
		LEFT JOIN hosted_sessions hs ON hs.learner_id = $1::uuid AND hs.counted_as = 'allowance'
			AND hs.started_at >= mo.m AND hs.started_at < mo.m + interval '1 month'
		GROUP BY m`, v.ID).Scan(&h.MonthStart, &h.Sessions, &h.UsedSeconds)
	if err != nil {
		return err
	}
	v.Hosted = h

	var m MachineView
	err = tx.QueryRow(ctx, `SELECT kind, state, coalesce(item_id, ''), created_at, expires_at FROM machines
		WHERE learner_id = $1::uuid AND ended_at IS NULL ORDER BY created_at DESC LIMIT 1`, v.ID).
		Scan(&m.Kind, &m.State, &m.Ticket, &m.StartedAt, &m.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	v.Machine = &m
	return nil
}
