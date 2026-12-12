package reaper

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kibanyadev/dojo/internal/exam/limits"
	"github.com/kibanyadev/dojo/internal/runner/backend"
)

var epoch = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

type fakeMachines struct {
	mu        sync.Mutex
	list      []backend.Instance
	listErr   error
	destroyed []uuid.UUID
	destroyEr map[uuid.UUID]error
	limits    int
	limitsErr error
	hang      bool // List, Destroy and ReapplyLimits block until their context ends
}

func (f *fakeMachines) block(ctx context.Context) error {
	if f.hang {
		<-ctx.Done()
		return ctx.Err()
	}
	return nil
}

func (f *fakeMachines) List(ctx context.Context) ([]backend.Instance, error) {
	if err := f.block(ctx); err != nil {
		return nil, err
	}
	return f.list, f.listErr
}

func (f *fakeMachines) Destroy(ctx context.Context, i backend.Instance) error {
	f.mu.Lock()
	f.destroyed = append(f.destroyed, i.MachineID)
	f.mu.Unlock()
	if err := f.block(ctx); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.destroyEr[i.MachineID]
}

func (f *fakeMachines) ReapplyLimits(ctx context.Context) error {
	f.mu.Lock()
	f.limits++
	f.mu.Unlock()
	if err := f.block(ctx); err != nil {
		return err
	}
	return f.limitsErr
}

func lab(age time.Duration) backend.Instance {
	return backend.Instance{MachineID: uuid.New(), Kind: backend.KindLab, CreatedAt: epoch.Add(-age)}
}

func newReaper(f *fakeMachines, buf *bytes.Buffer) *Reaper {
	return &Reaper{M: f, Now: func() time.Time { return epoch }, Log: slog.New(slog.NewTextHandler(buf, nil))}
}

// R7: warm lifetime + preparing cap + lab cap + margin is the 3 hours the reaper enforces.
func TestMaxAgeIsTheSumOfTheLifetimes(t *testing.T) {
	if got := WarmLifetime + PreparingCap + LabCap + Margin; got != 3*time.Hour {
		t.Fatalf("sum = %s, want 3h", got)
	}
	if MaxAge != 3*time.Hour {
		t.Fatalf("MaxAge = %s, want 3h", MaxAge)
	}
	// The oldest legal lab: claimed from the pool at its last minute, then a full preparing and lab cap.
	if oldest := WarmLifetime - time.Minute + PreparingCap + LabCap; oldest != 2*time.Hour+39*time.Minute || oldest >= MaxAge {
		t.Fatalf("oldest legal lab = %s", oldest)
	}
}

func TestSweepKeepsYoungAndDestroysOld(t *testing.T) {
	keep1, keep2, edge := lab(2*time.Hour+59*time.Minute), lab(2*time.Hour+39*time.Minute), lab(MaxAge)
	old1, old2 := lab(3*time.Hour+time.Minute), lab(30*time.Hour)
	f := &fakeMachines{list: []backend.Instance{keep1, old1, keep2, edge, old2}}
	var buf bytes.Buffer
	newReaper(f, &buf).Sweep(context.Background())
	if len(f.destroyed) != 2 || f.destroyed[0] != old1.MachineID || f.destroyed[1] != old2.MachineID {
		t.Fatalf("destroyed = %v", f.destroyed)
	}
	if !strings.Contains(buf.String(), old1.MachineID.String()) {
		t.Fatalf("the machine id is not logged: %s", buf.String())
	}
}

func TestSweepSkipsAnUnknownCreationTimeAndOtherKinds(t *testing.T) {
	noTime := backend.Instance{MachineID: uuid.New(), Kind: backend.KindLab, CreatedAt: time.Unix(0, 0)}
	other := lab(30 * time.Hour)
	other.Kind = "probe"
	f := &fakeMachines{list: []backend.Instance{noTime, other}}
	var buf bytes.Buffer
	newReaper(f, &buf).Sweep(context.Background())
	if len(f.destroyed) != 0 {
		t.Fatalf("destroyed = %v", f.destroyed)
	}
	if !strings.Contains(buf.String(), noTime.MachineID.String()) {
		t.Fatalf("an unknown creation time is not reported: %s", buf.String())
	}
}

func examMachine(age time.Duration) backend.Instance {
	m := lab(age)
	m.Kind = backend.KindExam
	return m
}

// R53: the exam backstop is 9 h 15 min, and a lab's 3 hours do not reap an exam.
func TestSweepExamBackstop(t *testing.T) {
	keep3h := examMachine(3*time.Hour + time.Minute)
	keep := examMachine(9*time.Hour + 14*time.Minute)
	edge := examMachine(limits.Backstop)
	old := examMachine(9*time.Hour + 16*time.Minute)
	oldLab := lab(3*time.Hour + time.Minute)
	f := &fakeMachines{list: []backend.Instance{keep3h, keep, edge, old, oldLab}}
	var buf bytes.Buffer
	newReaper(f, &buf).Sweep(context.Background())
	if len(f.destroyed) != 2 || f.destroyed[0] != old.MachineID || f.destroyed[1] != oldLab.MachineID {
		t.Fatalf("destroyed = %v, want the 9h16 exam and the 3h01 lab only", f.destroyed)
	}
	if !strings.Contains(buf.String(), old.MachineID.String()) {
		t.Fatalf("the exam machine id is not logged: %s", buf.String())
	}
}

func TestSweepNeverReapsAnExamWithoutCreationTime(t *testing.T) {
	m := examMachine(100 * time.Hour)
	m.CreatedAt = time.Unix(0, 0)
	f := &fakeMachines{list: []backend.Instance{m}}
	var buf bytes.Buffer
	newReaper(f, &buf).Sweep(context.Background())
	if len(f.destroyed) != 0 || !strings.Contains(buf.String(), m.MachineID.String()) {
		t.Fatalf("destroyed = %v, log = %s", f.destroyed, buf.String())
	}
}

func TestSweepLogsAnUnknownKind(t *testing.T) {
	m := lab(100 * time.Hour)
	m.Kind = "mystery"
	f := &fakeMachines{list: []backend.Instance{m}}
	var buf bytes.Buffer
	newReaper(f, &buf).Sweep(context.Background())
	if len(f.destroyed) != 0 || !strings.Contains(buf.String(), "mystery") {
		t.Fatalf("destroyed = %v, log = %s", f.destroyed, buf.String())
	}
}

// R53: the reaper's exam backstop is the constant that internal/exam/limits derives from the content bounds.
func TestExamMaxAgeIsTheLimitsBackstop(t *testing.T) {
	if ExamMaxAge != limits.Backstop {
		t.Fatalf("ExamMaxAge = %s, limits.Backstop = %s", ExamMaxAge, limits.Backstop)
	}
	longestShift := time.Duration(float64(limits.MaxDurationMinutes) * limits.MaxTimeFactor * float64(time.Minute))
	sum := limits.WarmLifetime + limits.PreparingCap + limits.UnconnectedWait + longestShift +
		time.Duration(limits.MaxPauseMinutes)*time.Minute + limits.PostDeadlineCap + limits.Margin
	if ExamMaxAge != sum {
		t.Fatalf("ExamMaxAge = %s, sum of the validation bounds = %s", ExamMaxAge, sum)
	}
}

func TestSweepGoesOnAfterAFailure(t *testing.T) {
	a, b := lab(4*time.Hour), lab(5*time.Hour)
	f := &fakeMachines{list: []backend.Instance{a, b}, destroyEr: map[uuid.UUID]error{a.MachineID: errors.New("docker down")}}
	var buf bytes.Buffer
	newReaper(f, &buf).Sweep(context.Background())
	if len(f.destroyed) != 2 {
		t.Fatalf("destroyed = %v", f.destroyed)
	}
	if !strings.Contains(buf.String(), "docker down") {
		t.Fatalf("the failure is not logged: %s", buf.String())
	}
}

func TestSweepSurvivesAListFailure(t *testing.T) {
	f := &fakeMachines{listErr: errors.New("boom")}
	var buf bytes.Buffer
	newReaper(f, &buf).Sweep(context.Background())
	if !strings.Contains(buf.String(), "boom") {
		t.Fatalf("log = %s", buf.String())
	}
}

func TestRunSweepsAndReappliesOnTheirTickers(t *testing.T) {
	old := lab(4 * time.Hour)
	f := &fakeMachines{list: []backend.Instance{old}}
	var buf bytes.Buffer
	r := newReaper(f, &buf)
	r.ReapEvery, r.LimitEvery = 5*time.Millisecond, 5*time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.Run(ctx); close(done) }()
	deadline := time.After(5 * time.Second)
	for {
		f.mu.Lock()
		n, l := len(f.destroyed), f.limits
		f.mu.Unlock()
		if n >= 2 && l >= 2 { // the first pass is immediate, the second comes from the ticker
			break
		}
		select {
		case <-deadline:
			t.Fatalf("destroyed %d times, limits %d times", n, l)
		case <-time.After(time.Millisecond):
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop")
	}
}

func TestDefaultIntervals(t *testing.T) {
	r := &Reaper{}
	r.defaults()
	if r.ReapEvery != 60*time.Second || r.LimitEvery != 10*time.Second || r.Now == nil || r.Log == nil {
		t.Fatalf("defaults = %+v", r)
	}
}

// A hung Docker call ends at its own timeout, so the next pass still happens.
func TestAHungCallDoesNotStallTheLoops(t *testing.T) {
	f := &fakeMachines{list: []backend.Instance{lab(4 * time.Hour)}, hang: true}
	var buf bytes.Buffer
	r := newReaper(f, &buf)
	r.ReapEvery, r.LimitEvery = time.Millisecond, time.Millisecond
	r.ListTimeout, r.DestroyTimeout, r.LimitTimeout = 20*time.Millisecond, 20*time.Millisecond, 20*time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.Run(ctx)
	deadline := time.After(5 * time.Second)
	for {
		f.mu.Lock()
		l := f.limits
		f.mu.Unlock()
		if l >= 3 { // each pass hangs until its own timeout, then the next starts
			return
		}
		select {
		case <-deadline:
			t.Fatalf("only %d limit passes: a hung call stalled the loop", l)
		case <-time.After(time.Millisecond):
		}
	}
}

func TestSweepBoundsAHungDestroy(t *testing.T) {
	f := &fakeMachines{list: []backend.Instance{lab(4 * time.Hour), lab(5 * time.Hour)}, hang: false}
	var buf bytes.Buffer
	r := newReaper(f, &buf)
	r.DestroyTimeout = 20 * time.Millisecond
	f.hang = false
	h := &hangDestroy{fakeMachines: f}
	r.M = h
	done := make(chan struct{})
	go func() { r.Sweep(context.Background()); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Sweep stalled on a hung destroy")
	}
	if len(f.destroyed) != 2 {
		t.Fatalf("destroyed = %d, want both attempted", len(f.destroyed))
	}
}

type hangDestroy struct{ *fakeMachines }

func (h *hangDestroy) Destroy(ctx context.Context, i backend.Instance) error {
	h.mu.Lock()
	h.destroyed = append(h.destroyed, i.MachineID)
	h.mu.Unlock()
	<-ctx.Done()
	return ctx.Err()
}

func TestSweepBoundsAHungList(t *testing.T) {
	f := &fakeMachines{hang: true}
	var buf bytes.Buffer
	r := newReaper(f, &buf)
	r.ListTimeout = 20 * time.Millisecond
	done := make(chan struct{})
	go func() { r.Sweep(context.Background()); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Sweep stalled on a hung list")
	}
	if !strings.Contains(buf.String(), "list failed") {
		t.Fatalf("log = %s", buf.String())
	}
}

func TestSweepAnnouncesOnlySuccessfulDestroys(t *testing.T) {
	bad, good := lab(MaxAge+time.Minute), lab(MaxAge+time.Minute)
	f := &fakeMachines{list: []backend.Instance{bad, good, lab(time.Minute)}, destroyEr: map[uuid.UUID]error{bad.MachineID: errors.New("docker")}}
	var got []string
	r := newReaper(f, &bytes.Buffer{})
	r.OnDestroy = func(id string) { got = append(got, id) }
	r.Sweep(context.Background())
	if len(got) != 1 || got[0] != good.MachineID.String() {
		t.Fatalf("OnDestroy = %v, want only %s", got, good.MachineID)
	}
}

type fakeCheckers struct {
	cutoffs []time.Time
	removed []string
	err     error
}

func (f *fakeCheckers) ReapCheckers(_ context.Context, before time.Time) ([]string, error) {
	f.cutoffs = append(f.cutoffs, before)
	return f.removed, f.err
}

// R73: a checker older than ten minutes is removed by every sweep, each removal logged.
func TestSweepRemovesOldCheckersAndLogsEach(t *testing.T) {
	var buf bytes.Buffer
	c := &fakeCheckers{removed: []string{"dojo-m-a", "dojo-m-b"}}
	r := newReaper(&fakeMachines{}, &buf)
	r.C = c
	r.Sweep(context.Background())
	if len(c.cutoffs) != 1 || !c.cutoffs[0].Equal(epoch.Add(-10*time.Minute)) {
		t.Fatalf("cutoffs = %v", c.cutoffs)
	}
	if out := buf.String(); strings.Count(out, "removed a checker") != 2 || !strings.Contains(out, "dojo-m-a") || !strings.Contains(out, "dojo-m-b") {
		t.Fatalf("log = %q", out)
	}
}

func TestSweepLogsACheckerFailureAndSweepsAgain(t *testing.T) {
	var buf bytes.Buffer
	c := &fakeCheckers{err: errors.New("net stuck")}
	r := newReaper(&fakeMachines{}, &buf)
	r.C = c
	r.Sweep(context.Background())
	r.Sweep(context.Background())
	if len(c.cutoffs) != 2 || !strings.Contains(buf.String(), "removing checkers failed") || !strings.Contains(buf.String(), "net stuck") {
		t.Fatalf("cutoffs %v, log %q", c.cutoffs, buf.String())
	}
}

func TestSweepRemovesCheckersWhenTheMachineListFails(t *testing.T) {
	var buf bytes.Buffer
	c := &fakeCheckers{}
	r := newReaper(&fakeMachines{listErr: errors.New("down")}, &buf)
	r.C = c
	r.Sweep(context.Background())
	if len(c.cutoffs) != 1 {
		t.Fatalf("cutoffs = %v", c.cutoffs)
	}
}

// A checker lives at most its readiness wait, the longest check and its teardown; the reaper must never meet one alive.
func TestCheckerAgeOutlivesTheLongestCheck(t *testing.T) {
	if life := 30*time.Second + backend.MaxCheckTimeout + 30*time.Second; life >= CheckerAge {
		t.Fatalf("a checker can live %s, too close to CheckerAge %s", life, CheckerAge)
	}
}
