package server

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kibanyadev/dojo/internal/server/repo"
)

// timerStore adds the timer pass to the fake store; the worker finds it by type, like repo.Store.
type timerStore struct {
	*fakeMachineStore
	endings []repo.TimerEnding
	err     error
	limits  []int
	failed  []string
}

func (t *timerStore) RunMachineTimers(_ context.Context, limit int) ([]repo.TimerEnding, error) {
	t.limits = append(t.limits, limit)
	return t.endings, t.err
}

func (t *timerStore) RecordLabFailed(_ context.Context, _ pgtype.UUID, item, reason, detail string) error {
	t.failed = append(t.failed, item+" "+reason+" "+detail)
	return nil
}

func newTimerWorker(endings []repo.TimerEnding, err error) (*MachineWorker, *timerStore) {
	log := &machineLog{}
	ts := &timerStore{fakeMachineStore: &fakeMachineStore{log: log, advance: true}, endings: endings, err: err}
	return &MachineWorker{Store: ts, Runner: &fakeMachineRunner{log: log}, Bundles: fakeMachineBundles{}, Batch: 4}, ts
}

// A queue timeout writes lab.failed (other, queue_timeout) and a suspended queued start writes lab.stopped; a
// row that only went to stopping writes nothing: the destroy does, later.
func TestMachineTimersWriteEventsForDirectEndings(t *testing.T) {
	w, ts := newTimerWorker([]repo.TimerEnding{
		{ID: muid(1), LearnerID: muid(4), ItemID: "r/a", EndReason: "queue_timeout", State: "failed"},
		{ID: muid(2), LearnerID: muid(5), ItemID: "r/b", EndReason: "suspended", State: "destroyed"},
		{ID: muid(3), LearnerID: muid(6), ItemID: "r/c", EndReason: "expired", State: "stopping"},
	}, nil)
	n, err := w.Tick(context.Background())
	if err != nil || n != 3 {
		t.Fatalf("tick %d %v", n, err)
	}
	if want := []string{"r/a other queue_timeout"}; !reflect.DeepEqual(ts.failed, want) {
		t.Fatalf("lab.failed %q, want %q", ts.failed, want)
	}
	if want := []string{"lab.stopped r/b"}; !reflect.DeepEqual(ts.events, want) {
		t.Fatalf("events %q, want %q", ts.events, want)
	}
	if !reflect.DeepEqual(ts.limits, []int{timerBatch}) {
		t.Fatalf("limits %v", ts.limits)
	}
}

// A failing timer pass never fails the tick: the worker keeps driving machines and the next tick retries.
func TestMachineTimersErrorDoesNotFailTick(t *testing.T) {
	w, _ := newTimerWorker(nil, errors.New("db down"))
	if n, err := w.Tick(context.Background()); err != nil || n != 0 {
		t.Fatalf("tick %d %v", n, err)
	}
}

// A store without the timer pass (a fake, or a test of another PR) ticks as before.
func TestMachineTimersAbsentStoreIsSkipped(t *testing.T) {
	w, _, _, _ := newMachineWorker(mlease("preparing", ""))
	if n, err := w.Tick(context.Background()); err != nil || n != 1 {
		t.Fatalf("tick %d %v", n, err)
	}
}
