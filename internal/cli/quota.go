package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

const (
	localLabsNote   = "Local labs on your own computer have no limit."
	quotaNeedsLogin = "Hosted hours need dojo login."
	quotaUnknown    = "Hosted hours: unknown (the API did not answer)."
)

// quotaView is the quota object of GET /v1/me (design 3.12).
type quotaView struct {
	Month      string     `json:"month"`
	UsedS      int64      `json:"used_s"`
	AllowanceS int64      `json:"allowance_s"`
	LeftS      int64      `json:"left_s"`
	SoftCapS   *int64     `json:"soft_cap_s"`
	HardCapS   *int64     `json:"hard_cap_s"`
	State      string     `json:"state"`
	ResetsAt   *time.Time `json:"resets_at"`
}

// fetchQuota reads the quota from /v1/me; nil means the API did not give one.
func (a *App) fetchQuota(ctx context.Context) (q *quotaView, status int, err error) {
	r, err := a.hostedAPI(ctx, http.MethodGet, "/v1/me", nil)
	if err != nil {
		return nil, 0, err
	}
	if r.status != http.StatusOK {
		return nil, r.status, nil
	}
	var me struct {
		Quota *quotaView `json:"quota"`
	}
	if json.Unmarshal(r.body, &me) != nil || me.Quota == nil || me.Quota.ResetsAt == nil {
		return nil, r.status, nil
	}
	return me.Quota, r.status, nil
}

// quotaCmd is dojo status --quota: the hours view of E4, read from /v1/me.
func (a *App) quotaCmd(ctx context.Context) error {
	q, status, err := a.fetchQuota(ctx)
	switch {
	case errors.Is(err, errNoToken), status == http.StatusUnauthorized:
		fmt.Fprintln(a.Out, quotaNeedsLogin)
	case err != nil || q == nil:
		fmt.Fprintln(a.Out, quotaUnknown)
	default:
		fmt.Fprintln(a.Out, q.line())
	}
	return nil
}

func (q *quotaView) line() string {
	reset := resetDate(*q.ResetsAt)
	switch {
	case q.State == "out":
		return fmt.Sprintf("Hosted hours this month: all %s used. They reset on %s. %s", hoursText(q.AllowanceS), reset, localLabsNote)
	case q.SoftCapS != nil && q.HardCapS != nil:
		return fmt.Sprintf("Hosted hours this month: %s used. Fair use: past %s we ask you to buy an hour pack, and hosted machines stop at %s. They reset on %s.",
			hoursText(q.UsedS), hoursText(*q.SoftCapS), hoursText(*q.HardCapS), reset)
	}
	running := ""
	if q.State == "low" {
		running = " They are running low."
	}
	return fmt.Sprintf("Hosted hours this month: %s used of %s, %s left.%s They reset on %s.",
		hoursText(q.UsedS), hoursText(q.AllowanceS), hoursText(q.LeftS), running, reset)
}

// resetDate is the UTC calendar day the month resets on, as the E4 mail writes it.
func resetDate(t time.Time) string { return t.UTC().Format("2 January") }

// hoursText reads "45 min", "3 h 20 min" or "10 h"; seconds under a minute are dropped.
func hoursText(s int64) string {
	m := max(s, 0) / 60
	h, m := m/60, m%60
	switch {
	case h == 0:
		return fmt.Sprintf("%d min", m)
	case m == 0:
		return fmt.Sprintf("%d h", h)
	}
	return fmt.Sprintf("%d h %d min", h, m)
}

// outOfHours prints the copy for a start refused with hours_used or fair_use_reached. The 403 holds
// only resets_at, so the allowance comes from /v1/me when it answers; without it the number is left out.
func (a *App) outOfHours(ctx context.Context, r *apiReply) {
	var resets time.Time
	var body struct {
		ResetsAt time.Time `json:"resets_at"`
	}
	if json.Unmarshal(r.body, &body) == nil {
		resets = body.ResetsAt
	}
	q, _, _ := a.fetchQuota(ctx)
	if resets.IsZero() && q != nil {
		resets = *q.ResetsAt
	}
	if resets.IsZero() {
		resets = time.Date(a.now().UTC().Year(), a.now().UTC().Month()+1, 1, 0, 0, 0, 0, time.UTC)
	}
	month := resets.UTC().AddDate(0, -1, 0).Format("January")
	var hours int64
	if q != nil {
		hours = q.AllowanceS
		if r.code == "fair_use_reached" {
			hours = 0
			if q.HardCapS != nil {
				hours = *q.HardCapS
			}
		}
	}
	var b strings.Builder
	if r.code == "fair_use_reached" {
		b.WriteString("You have reached the fair-use limit")
		if hours > 0 {
			b.WriteString(" of " + hoursText(hours))
		}
		b.WriteString(" of hosted time for " + month + ".")
	} else {
		b.WriteString("You have used your ")
		if hours >= 3600 && hours%3600 == 0 {
			fmt.Fprintf(&b, "%d ", hours/3600)
		}
		b.WriteString("hosted hours for " + month + ".")
	}
	fmt.Fprintf(a.Out, "%s They reset on %s. %s\n", b.String(), resetDate(resets), localLabsNote)
}
