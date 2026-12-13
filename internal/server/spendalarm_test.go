package server

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"
)

type fakeSpend struct {
	secs  int64
	flag  string
	err   error
	reads int
}

func (f *fakeSpend) ExamMachineSeconds(context.Context) (int64, error) {
	f.reads++
	return f.secs, f.err
}
func (f *fakeSpend) GetSystemFlag(context.Context, string) ([]byte, error) {
	return []byte(f.flag), nil
}

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var b bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&b, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return &b
}

func TestSpendAlarmLogsOncePerUTCDay(t *testing.T) {
	logs := captureLog(t)
	day := time.Date(2026, 12, 13, 23, 59, 0, 0, time.UTC)
	st := &fakeSpend{secs: 1000 * 3600, flag: "1000"}
	a := &SpendAlarm{Store: st, Now: func() time.Time { return day }}
	for i, want := range []bool{true, false, false} {
		if got, err := a.Check(context.Background()); err != nil || got != want {
			t.Fatalf("check %d = %v, %v, want %v", i, got, err, want)
		}
	}
	day = day.Add(2 * time.Minute)
	if got, _ := a.Check(context.Background()); !got {
		t.Error("the next UTC day did not log")
	}
	if n := strings.Count(logs.String(), "msg=exam_spend_alarm"); n != 2 || !strings.Contains(logs.String(), "level=ERROR") {
		t.Errorf("log lines = %d: %s", n, logs)
	}
}

func TestSpendAlarmStaysQuietBelowOffMissingAndMalformed(t *testing.T) {
	for name, st := range map[string]*fakeSpend{
		"below":     {secs: 1000*3600 - 1, flag: "1000"},
		"off":       {secs: 9999 * 3600, flag: "0"},
		"missing":   {secs: 9999 * 3600, flag: ""},
		"malformed": {secs: 9999 * 3600, flag: `"lots"`},
	} {
		logs := captureLog(t)
		got, err := (&SpendAlarm{Store: st}).Check(context.Background())
		if err != nil || got || strings.Contains(logs.String(), "exam_spend_alarm") {
			t.Errorf("%s: logged %v, err %v, %s", name, got, err, logs)
		}
	}
}

func TestSpendAlarmReturnsAReadError(t *testing.T) {
	st := &fakeSpend{flag: "1", err: errors.New("down")}
	if got, err := (&SpendAlarm{Store: st}).Check(context.Background()); got || err == nil {
		t.Errorf("got %v, %v", got, err)
	}
}
