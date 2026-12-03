package repo

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// Quota is the hosted-hours object of GET /v1/me (design 3.12, R33 to R35). Exam time is never in it.
type Quota struct {
	Plan      string    `json:"plan"`
	Month     string    `json:"month"`
	UsedS     int64     `json:"used_s"`
	Allowance int64     `json:"allowance_s"`
	LeftS     int64     `json:"left_s"`
	PackLeftS int64     `json:"pack_left_s"`
	SoftCapS  *int64    `json:"soft_cap_s"`
	HardCapS  *int64    `json:"hard_cap_s"`
	State     string    `json:"state"`
	ResetsAt  time.Time `json:"resets_at"`
}

// HoursUsedError refuses a start with less than minLeftS seconds left (R34); ErrFairUse is a Supporter at the hard
// cap, defined for M8 and unreachable while every plan is free (R35).
var (
	ErrFairUse = errors.New("fair use reached")
	// minLeftS is where a start is refused and E4's 100 percent mail is queued (queue_hours_mail uses the same 60).
	minLeftS int64 = 60
)

// HoursUsedError carries the reset date of the refused start.
type HoursUsedError struct{ ResetsAt time.Time }

func (e *HoursUsedError) Error() string { return "hosted hours used" }

// hoursFlag mirrors queue_hours_mail's parse: a JSON integer of 1 to 4 digits, else 0 (so a bad flag stops starts).
var hoursFlag = regexp.MustCompile(`^[0-9]{1,4}$`)

func flagHours(ctx context.Context, db DBTX, key string) int64 {
	var raw []byte
	if err := db.QueryRow(ctx, "SELECT value::text FROM system_flags WHERE key = $1", key).Scan(&raw); err != nil || !hoursFlag.Match(raw) {
		return 0
	}
	n, _ := strconv.ParseInt(string(raw), 10, 64)
	return n
}

// planOf resolves a learner's plan. Until M8 every learner is Free (R35); nothing reads subscriptions,
// hour_packs or comp_grants.
func planOf(context.Context, DBTX, pgtype.UUID) string { return "free" }

// usedSQL is queue_hours_mail's month sum: the allowance sessions started in the UTC month of $2, an open one
// counted up to now. It returns the month start, the next month start and the seconds.
const usedSQL = `WITH w AS (SELECT date_trunc('month', $2::timestamptz AT TIME ZONE 'UTC') AT TIME ZONE 'UTC' AS f)
SELECT w.f, w.f + interval '1 month', coalesce((SELECT sum(coalesce(seconds, greatest(0, extract(epoch FROM clock_timestamp() - started_at))::int))
    FROM hosted_sessions WHERE learner_id = $1 AND counted_as = 'allowance' AND started_at >= w.f AND started_at < w.f + interval '1 month'), 0)::bigint
FROM w`

// ReadQuota reads the learner's quota for the month of at (R33), fresh on every call.
func ReadQuota(ctx context.Context, db DBTX, learner pgtype.UUID, at time.Time) (Quota, error) {
	var from, next time.Time
	var used int64
	if err := db.QueryRow(ctx, usedSQL, learner, at).Scan(&from, &next, &used); err != nil {
		return Quota{}, fmt.Errorf("month sum: %w", err)
	}
	plan := planOf(ctx, db, learner)
	free := flagHours(ctx, db, "free_hosted_h") * 3600
	var soft, hard int64
	if plan == "supporter" {
		soft, hard = flagHours(ctx, db, "supporter_soft_cap_h")*3600, flagHours(ctx, db, "supporter_hard_cap_h")*3600
	}
	return buildQuota(plan, from, next, used, free, soft, hard), nil
}

// buildQuota is the pure shape of 3.12: Free has the allowance and no caps; a Supporter's allowance is the hard
// cap and both caps are set. Packs read as 0 until M8.
func buildQuota(plan string, from, next time.Time, used, free, soft, hard int64) Quota {
	q := Quota{Plan: plan, Month: from.UTC().Format("2006-01"), UsedS: used, Allowance: free, ResetsAt: next.UTC()}
	low := used*100 >= free*80
	if plan == "supporter" {
		q.Allowance, q.SoftCapS, q.HardCapS = hard, &soft, &hard
		low = used >= soft
	}
	q.LeftS = max(0, q.Allowance-used) + q.PackLeftS
	switch {
	case q.LeftS < minLeftS:
		q.State = "out"
	case low:
		q.State = "low"
	default:
		q.State = "ok"
	}
	return q
}

// ReadQuota reads a learner's quota now, on the store's pool.
func (s *Store) ReadQuota(ctx context.Context, learner pgtype.UUID) (Quota, error) {
	return ReadQuota(ctx, s.pool, learner, time.Now())
}

// QuotaEndsAt is the seam for the activity poll (PR 12): the time a session that opened at startedAt must stop,
// startedAt plus the seconds left in the month of startedAt (R33, R34). Call it with the poll's transaction
// before inserting the session, so the new row's own elapsed time is not counted twice.
func QuotaEndsAt(ctx context.Context, db DBTX, learner pgtype.UUID, startedAt time.Time) (time.Time, error) {
	q, err := ReadQuota(ctx, db, learner, startedAt)
	if err != nil {
		return time.Time{}, err
	}
	return startedAt.Add(time.Duration(q.LeftS) * time.Second), nil
}

// checkHours refuses a start with no hours left (R34); it runs on the start's transaction.
func checkHours(ctx context.Context, tx pgx.Tx, learner pgtype.UUID) error {
	q, err := ReadQuota(ctx, tx, learner, time.Now())
	if err != nil {
		return err
	}
	if q.LeftS < minLeftS {
		return &HoursUsedError{ResetsAt: q.ResetsAt}
	}
	return nil
}
