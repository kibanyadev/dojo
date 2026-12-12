// Package reaper is the runner's own backstop (technical design 3.11, R7 and R18): it destroys any lab
// instance older than three hours (an exam instance, 9 h 15 min: R53) whatever the API says, and keeps
// every machine's limits applied.
package reaper

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/kibanyadev/dojo/internal/exam/limits"
	"github.com/kibanyadev/dojo/internal/runner/backend"
)

// The lifetimes that add up to MaxAge (R7). The oldest legal lab is a warm machine claimed at its last
// minute: it then gets the preparing cap and the lab cap, and the margin covers the rest.
const (
	WarmLifetime = time.Hour
	PreparingCap = 10 * time.Minute
	LabCap       = 90 * time.Minute
	Margin       = 20 * time.Minute
	MaxAge       = WarmLifetime + PreparingCap + LabCap + Margin
)

// ExamMaxAge is the backstop for an exam instance (R53). It is the one number internal/exam/limits derives
// from the content bounds; the unit test sums those bounds against it.
const ExamMaxAge = limits.Backstop

// CheckerAge is how old a checker's container, network or keys volume must be before the reaper removes it
// (R73): a check lasts at most 60 s, so anything older is a leak.
const CheckerAge = 10 * time.Minute

// Per-call limits, so a hung Docker call cannot stall a loop forever.
const (
	defaultListTimeout    = 15 * time.Second
	defaultDestroyTimeout = time.Minute
	defaultLimitTimeout   = 10 * time.Second // one whole re-apply pass
)

// Machines is the part of the backend the reaper uses; *container.Backend implements it.
type Machines interface {
	List(ctx context.Context) ([]backend.Instance, error)
	Destroy(ctx context.Context, inst backend.Instance) error
	// ReapplyLimits sets the memory and pids limits back on every machine (R18).
	ReapplyLimits(ctx context.Context) error
}

// Checkers is the part of the backend that removes leaked checkers; *container.Backend implements it.
type Checkers interface {
	// ReapCheckers removes this scope's checkers created before the cutoff and returns the names removed.
	ReapCheckers(ctx context.Context, before time.Time) ([]string, error)
}

// Reaper sweeps every ReapEvery and re-applies limits every LimitEvery; zero values mean 60 s and 10 s.
type Reaper struct {
	M                     Machines
	C                     Checkers // optional: when set, each sweep also removes leaked checkers
	Now                   func() time.Time
	Log                   *slog.Logger
	ReapEvery, LimitEvery time.Duration
	// ListTimeout, DestroyTimeout and LimitTimeout default to 15 s, 60 s and 10 s.
	ListTimeout, DestroyTimeout, LimitTimeout time.Duration
	// OnDestroy, when set, is called with the id of each machine destroyed, so its open streams end (3.12).
	OnDestroy func(id string)
}

func (r *Reaper) defaults() {
	if r.Now == nil {
		r.Now = time.Now
	}
	if r.Log == nil {
		r.Log = slog.Default()
	}
	if r.ReapEvery == 0 {
		r.ReapEvery = 60 * time.Second
	}
	if r.LimitEvery == 0 {
		r.LimitEvery = 10 * time.Second
	}
	for p, d := range map[*time.Duration]time.Duration{&r.ListTimeout: defaultListTimeout, &r.DestroyTimeout: defaultDestroyTimeout, &r.LimitTimeout: defaultLimitTimeout} {
		if *p == 0 {
			*p = d
		}
	}
}

// maxAgeOf is the hard cap of a kind: MaxAge for a lab, ExamMaxAge for an exam machine.
func maxAgeOf(kind string) (time.Duration, bool) {
	switch kind {
	case backend.KindLab:
		return MaxAge, true
	case backend.KindExam:
		return ExamMaxAge, true
	}
	return 0, false
}

// Sweep destroys every lab created more than MaxAge ago and every exam machine more than ExamMaxAge ago,
// and logs its machine id. A failure is logged and the next machine is tried; the next sweep retries. An unknown creation time is reported, never reaped:
// reading it as 1970 would destroy every learner's lab at once.
func (r *Reaper) Sweep(ctx context.Context) {
	r.defaults()
	defer r.sweepCheckers(ctx)
	lctx, lcancel := context.WithTimeout(ctx, r.ListTimeout)
	list, err := r.M.List(lctx)
	lcancel()
	if err != nil {
		r.Log.Error("reaper: list failed", "error", err)
		return
	}
	now := r.Now()
	for _, m := range list {
		maxAge, ok := maxAgeOf(m.Kind)
		if !ok { // List drops invalid kinds; reaping an unknown one at the lab age would kill exams of a newer runner
			r.Log.Warn("reaper: machine has an unknown kind, not reaped", "machine", m.MachineID, "kind", m.Kind)
			continue
		}
		if m.CreatedAt.Unix() <= 0 {
			r.Log.Warn("reaper: machine has no creation time, not reaped", "machine", m.MachineID)
			continue
		}
		if now.Sub(m.CreatedAt) <= maxAge {
			continue
		}
		dctx, cancel := context.WithTimeout(ctx, r.DestroyTimeout)
		err := r.M.Destroy(dctx, m)
		cancel()
		if err != nil {
			r.Log.Error("reaper: destroy failed", "machine", m.MachineID, "error", err)
			continue
		}
		if r.OnDestroy != nil {
			r.OnDestroy(m.MachineID.String())
		}
		r.Log.Warn("reaper: destroyed a machine older than the hard cap", "machine", m.MachineID, "kind", m.Kind, "created_at", m.CreatedAt, "max_age", maxAge)
	}
}

// sweepCheckers removes the checkers older than CheckerAge and logs each removal; a failure is logged and the
// next sweep retries it.
func (r *Reaper) sweepCheckers(ctx context.Context) {
	if r.C == nil {
		return
	}
	cctx, cancel := context.WithTimeout(ctx, r.DestroyTimeout)
	defer cancel()
	removed, err := r.C.ReapCheckers(cctx, r.Now().Add(-CheckerAge))
	for _, name := range removed {
		r.Log.Warn("reaper: removed a checker older than its cap", "checker", name, "max_age", CheckerAge)
	}
	if err != nil {
		r.Log.Error("reaper: removing checkers failed", "error", err)
	}
}

// Run sweeps and re-applies limits until ctx ends; each starts at once, so a restarted runner cleans up
// without waiting a minute.
func (r *Reaper) Run(ctx context.Context) {
	r.defaults()
	var wg sync.WaitGroup
	loop := func(every time.Duration, f func()) {
		defer wg.Done()
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			f()
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}
	wg.Add(2)
	go loop(r.ReapEvery, func() { r.Sweep(ctx) })
	go loop(r.LimitEvery, func() {
		lctx, cancel := context.WithTimeout(ctx, r.LimitTimeout)
		defer cancel()
		if err := r.M.ReapplyLimits(lctx); err != nil && ctx.Err() == nil {
			r.Log.Error("reaper: re-applying limits failed", "error", err)
		}
	})
	wg.Wait()
}
