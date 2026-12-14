package server

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kibanyadev/dojo/internal/runnerapi"
	"github.com/kibanyadev/dojo/internal/server/repo"
)

type fakeTeardownStore struct {
	leased   []repo.LeaseTeardownJobsRow
	finished []pgtype.UUID
	failed   []repo.FailTeardownJobParams
	adopted  []string
}

func (f *fakeTeardownStore) LeaseTeardownJobs(context.Context, int32) ([]repo.LeaseTeardownJobsRow, error) {
	return f.leased, nil
}
func (f *fakeTeardownStore) FinishTeardownJob(_ context.Context, id pgtype.UUID) (int64, error) {
	f.finished = append(f.finished, id)
	return 1, nil
}
func (f *fakeTeardownStore) FailTeardownJob(_ context.Context, p repo.FailTeardownJobParams) (int64, error) {
	f.failed = append(f.failed, p)
	return 1, nil
}
func (f *fakeTeardownStore) AdoptOrphanDisk(_ context.Context, id string) (int64, error) {
	f.adopted = append(f.adopted, id)
	return 1, nil
}

type fakeDisks struct {
	err     error
	deleted []string
	listed  []runnerapi.Disk
	listErr error
}

func (f *fakeDisks) DeleteDisk(_ context.Context, id string) error {
	f.deleted = append(f.deleted, id)
	return f.err
}
func (f *fakeDisks) ListDisks(context.Context) ([]runnerapi.Disk, error) { return f.listed, f.listErr }

func tdLease(tries int32) []repo.LeaseTeardownJobsRow {
	return []repo.LeaseTeardownJobsRow{{ID: pgtype.UUID{Bytes: [16]byte{1}, Valid: true}, ResourceID: "disk-1", Tries: tries}}
}

func TestTeardownTickOutcomes(t *testing.T) {
	for _, c := range []struct {
		name     string
		err      error
		tries    int32
		done     bool
		delay    float64
		errParts string
	}{
		{"deleted", nil, 0, true, 0, ""},
		{"runner 404 is done", runnerapi.ErrNotFound, 2, true, 0, ""},
		{"in use retries in a minute", runnerapi.ErrInUse, 0, false, 60, "still exists"},
		{"second failure waits 5 minutes", errors.New("boom"), 1, false, 300, "boom"},
		{"third waits 15", errors.New("boom"), 2, false, 900, "boom"},
		{"fourth waits an hour", errors.New("boom"), 3, false, 3600, "boom"},
		{"then hourly, never given up", errors.New("boom"), 40, false, 3600, "boom"},
		{"long error is one short line", errors.New("a\nb" + strings.Repeat("x", 900)), 0, false, 60, "a b"},
	} {
		t.Run(c.name, func(t *testing.T) {
			st, rn := &fakeTeardownStore{leased: tdLease(c.tries)}, &fakeDisks{err: c.err}
			n, err := (&TeardownWorker{Store: st, Runner: rn}).Tick(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if len(rn.deleted) != 1 || rn.deleted[0] != "disk-1" {
				t.Fatalf("deleted %v", rn.deleted)
			}
			if c.done {
				if n != 1 || len(st.finished) != 1 || len(st.failed) != 0 {
					t.Fatalf("n=%d finished=%d failed=%d", n, len(st.finished), len(st.failed))
				}
				return
			}
			if n != 0 || len(st.finished) != 0 || len(st.failed) != 1 {
				t.Fatalf("n=%d finished=%d failed=%d", n, len(st.finished), len(st.failed))
			}
			f := st.failed[0]
			if f.DelaySeconds != c.delay || !strings.Contains(f.LastError, c.errParts) || strings.ContainsAny(f.LastError, "\n") || len(f.LastError) > 500 {
				t.Fatalf("fail %+v", f)
			}
		})
	}
}

func TestTeardownSweepAdoptsOnlyOldDisks(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	st := &fakeTeardownStore{}
	rn := &fakeDisks{listed: []runnerapi.Disk{
		{ID: "old", DetachedAt: now.Add(-61 * time.Minute)},
		{ID: "edge", DetachedAt: now.Add(-time.Hour)},
		{ID: "young", DetachedAt: now.Add(-59 * time.Minute)},
		{ID: "unknown"},
	}}
	w := &TeardownWorker{Store: st, Runner: rn, Now: func() time.Time { return now }}
	if err := w.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(st.adopted); got != "[old edge]" {
		t.Fatalf("adopted %s", got)
	}
	rn.listErr = errors.New("down")
	if err := w.Sweep(context.Background()); err == nil {
		t.Fatal("a failed list must be an error")
	}
}
