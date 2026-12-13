//go:build integration

package server_test

import (
	"bytes"
	"context"
	"log/slog"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kibanyadev/dojo/internal/server"
	"github.com/kibanyadev/dojo/internal/server/repo"
)

// The exam spend alarm (design 3.14, PR 20, R87) against the real database.

func TestSpendFlagSeededAtOneThousand(t *testing.T) {
	if got := asOwner(t, "SELECT value::text FROM system_flags WHERE key = 'exam_spend_alarm_h'"); got != "1000" {
		t.Fatalf("seed = %q", got)
	}
}

func TestSpendAlarmCountsExamHoursThisMonthAndLogsOncePerDay(t *testing.T) {
	l := machinesLearner(t)
	const monthStart = "date_trunc('month', now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC'"
	base, err := strconv.ParseInt(asOwner(t, "SELECT coalesce(sum(coalesce(seconds, extract(epoch FROM now() - started_at)::bigint)), 0) FROM hosted_sessions "+
		"WHERE counted_as = 'exam' AND started_at >= "+monthStart), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	baseH := base / 3600
	ses := func(started, ended, secs, as string) {
		asOwner(t, "INSERT INTO hosted_sessions (org_id, learner_id, started_at, ended_at, seconds, counted_as) SELECT org_id, id, "+
			started+", "+ended+", "+secs+", '"+as+"' FROM learners WHERE id = '"+l+"'")
	}
	ses(monthStart+" + interval '1 minute'", monthStart+" + interval '2 hours 1 minute'", "7200", "exam")
	ses("greatest("+monthStart+", now() - interval '1 hour')", "NULL", "NULL", "exam")
	ses(monthStart+" + interval '1 minute'", monthStart+" + interval '10 hours 1 minute'", "14400", "allowance")
	ses(monthStart+" - interval '3 days'", monthStart+" - interval '3 days' + interval '4 hours'", "14400", "exam")

	store, err := repo.Open(context.Background(), apiDBURL(t)+"&application_name=pr20-spend")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	orig := asOwner(t, "SELECT value::text FROM system_flags WHERE key = 'exam_spend_alarm_h'")
	t.Cleanup(func() {
		asOwner(t, "UPDATE system_flags SET value = '"+orig+"'::jsonb WHERE key = 'exam_spend_alarm_h'")
	})
	set := func(h int64) {
		asOwner(t, "UPDATE system_flags SET value = '"+strconv.FormatInt(h, 10)+"'::jsonb WHERE key = 'exam_spend_alarm_h'")
	}
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	day := time.Date(2026, 12, 13, 8, 0, 0, 0, time.UTC)
	check := func() bool {
		a := &server.SpendAlarm{Store: store.Queries(), Now: func() time.Time { return day }}
		got, err := a.Check(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return got
	}

	set(baseH + 5)
	if check() {
		t.Error("logged below the alarm: lab or last month sessions were counted")
	}
	set(0)
	if check() {
		t.Error("logged with the alarm off")
	}
	set(baseH + 2)
	a := &server.SpendAlarm{Store: store.Queries(), Now: func() time.Time { return day }}
	for i, want := range []bool{true, false, false} {
		if got, err := a.Check(context.Background()); err != nil || got != want {
			t.Fatalf("check %d = %v, %v, want %v", i, got, err, want)
		}
	}
	day = day.Add(24 * time.Hour)
	if got, _ := a.Check(context.Background()); !got {
		t.Error("no log on the next UTC day")
	}
	if n := strings.Count(logs.String(), "msg=exam_spend_alarm"); n != 2 {
		t.Errorf("log lines = %d: %s", n, logs.String())
	}
}
