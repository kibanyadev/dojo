package server

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kibanyadev/dojo/internal/flags"
)

// spendAlarmEvery is the alarm check's period; it logs at most once per UTC day (design 3.14, R87).
const spendAlarmEvery = 5 * time.Minute

// SpendStore is the alarm's reads; *repo.Queries is one.
type SpendStore interface {
	ExamMachineSeconds(ctx context.Context) (int64, error)
	GetSystemFlag(ctx context.Context, key string) ([]byte, error)
}

// SpendAlarm logs exam_spend_alarm once per task per UTC day while the month's exam machine hours are at or over the
// flag. It never stops an exam.
type SpendAlarm struct {
	Store SpendStore
	// Now is the clock; time.Now when nil.
	Now func() time.Time

	lastDay string
}

// RunSpendAlarm checks every spendAlarmEvery until ctx ends; a failed check is logged and retried.
func RunSpendAlarm(ctx context.Context, a *SpendAlarm) {
	t := time.NewTicker(spendAlarmEvery)
	defer t.Stop()
	for {
		if _, err := a.Check(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("exam spend check failed", "error", oneLineErr(err))
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Check logs the alarm when it is due and reports whether it did. A missing or malformed flag reads as off.
func (a *SpendAlarm) Check(ctx context.Context) (bool, error) {
	now := time.Now
	if a.Now != nil {
		now = a.Now
	}
	day := now().UTC().Format("2006-01-02")
	if day == a.lastDay {
		return false, nil
	}
	raw, err := a.Store.GetSystemFlag(ctx, flags.SpendAlarmKey)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, err
	}
	var alarmH int
	if v, ok := flags.Decode(flags.SpendAlarmKey, raw); ok {
		alarmH = v.Int
	}
	if alarmH == 0 {
		return false, nil
	}
	secs, err := a.Store.ExamMachineSeconds(ctx)
	if err != nil {
		return false, err
	}
	if !flags.SpendOver(secs, alarmH) {
		return false, nil
	}
	slog.Error("exam_spend_alarm", "hours", secs/3600, "alarm_hours", alarmH)
	a.lastDay = day
	return true, nil
}
