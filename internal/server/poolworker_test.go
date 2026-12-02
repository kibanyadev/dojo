package server

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/kibanyadev/dojo/internal/server/repo"
)

// poolStore is a machine store that also balances the pool.
type poolStore struct {
	*fakeMachineStore
	calls int
	res   repo.PoolResult
	err   error
}

func (p *poolStore) BalancePool(context.Context) (repo.PoolResult, error) {
	p.calls++
	p.log.add("balance")
	return p.res, p.err
}

// The pool step runs before the leases, so a row it admits or creates is worked in the same tick.
func TestMachineWorkerBalancesThePoolBeforeLeasing(t *testing.T) {
	w, st, _, log := newMachineWorker(mlease("preparing", "machine"))
	st.logLease = true
	ps := &poolStore{fakeMachineStore: st, res: repo.PoolResult{Admitted: 1}}
	w.Store = ps
	if _, err := w.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if ps.calls != 1 {
		t.Fatalf("balance calls: %d", ps.calls)
	}
	if want := []string{"balance", "lease"}; !reflect.DeepEqual(log.calls[:2], want) {
		t.Fatalf("order %q, want it to start with %q", log.calls, want)
	}
}

// A failed pool step is logged and never stops the machine steps of the same tick.
func TestMachineWorkerPoolErrorDoesNotStopTheTick(t *testing.T) {
	w, st, _, _ := newMachineWorker(mlease("preparing", ""))
	w.Store = &poolStore{fakeMachineStore: st, err: errors.New("db down")}
	n, err := w.Tick(context.Background())
	if err != nil || n != 1 {
		t.Fatalf("tick: %d %v", n, err)
	}
}

// A store without the pool step (a fake, or a future backend) just skips it.
func TestMachineWorkerWithoutPoolStore(t *testing.T) {
	w, _, _, log := newMachineWorker(mlease("preparing", ""))
	if n, err := w.Tick(context.Background()); err != nil || n != 1 {
		t.Fatalf("tick: %d %v", n, err)
	}
	for _, c := range log.calls {
		if c == "balance" {
			t.Fatal("balanced without a pool store")
		}
	}
}
