package server

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kibanyadev/dojo/internal/server/repo"
)

const (
	// examSweepEvery is 2.7's pass interval.
	examSweepEvery = 15 * time.Second
	// examSweepBatch bounds the rows each step takes in one pass; the rest wait for the next.
	examSweepBatch = 50
	// examSweepTimeout bounds the database steps of one pass.
	examSweepTimeout = 2 * time.Minute
	// examAccessTimeout bounds the access step, which runs last on its own budget: a runner outage (SetKeys up to 20 s,
	// Disconnect up to 15 s per row) never starves the database steps.
	examAccessTimeout = 90 * time.Second
	// examBackoffMax is the most passes a row that keeps failing is skipped.
	examBackoffMax = 16
)

// ExamAccessStore is what the access sync reads and records.
type ExamAccessStore interface {
	ExamAccessView(ctx context.Context, learner, attempt pgtype.UUID) (repo.ExamAccessView, bool, error)
	LearnerKey(ctx context.Context, learner pgtype.UUID) (string, error)
	RecordExamAccess(ctx context.Context, v repo.ExamAccessView, sent string) (bool, error)
}

// ExamAccess makes the exam machine match the attempt (R56): a paused attempt has an empty learner.pub and no open
// connection, a running one has the learner's key. It is built once in cmd/ for the sweeper and the pause routes (13b).
type ExamAccess struct {
	Store  ExamAccessStore
	Runner Runner
}

// Sync re-reads the attempt (state, access, runner) under its locks, which it releases before calling the runner, and
// sends what that state calls for. A paused attempt is closed whatever access says (the learner is root on the machine
// and may have written the key back); a running one is opened only when access is closed. The record that follows is
// guarded on the state it acted on (RecordExamAccess), so a pause or resume that landed during the call is never
// overwritten. It reports whether the runner was called and the call recorded.
func (a *ExamAccess) Sync(ctx context.Context, d repo.ExamDue) (bool, error) {
	if a == nil || a.Runner == nil {
		return false, nil
	}
	v, ok, err := a.Store.ExamAccessView(ctx, d.Learner, d.Attempt)
	if err != nil || !ok || v.RunnerID == "" {
		return false, err
	}
	switch {
	case v.State == "paused":
		return a.Close(ctx, v)
	case v.State == "running" && v.Access == "closed":
		return a.Open(ctx, v)
	}
	return false, nil
}

// Close empties learner.pub, closes every connection and records closed (R56). The key goes first, so nothing can
// reconnect between the two calls.
func (a *ExamAccess) Close(ctx context.Context, v repo.ExamAccessView) (bool, error) {
	if err := a.Runner.SetKeys(ctx, v.RunnerID, nil); err != nil {
		return false, err
	}
	if err := a.Runner.Disconnect(ctx, v.RunnerID); err != nil {
		// The key is gone: record that, so a resume that raced this call is opened again by the next pass.
		_, _ = a.Store.RecordExamAccess(ctx, v, "closed")
		return false, err
	}
	return a.Store.RecordExamAccess(ctx, v, "closed")
}

// Open writes the learner's key back and records open.
func (a *ExamAccess) Open(ctx context.Context, v repo.ExamAccessView) (bool, error) {
	key, err := a.Store.LearnerKey(ctx, v.Learner)
	if err != nil {
		return false, err
	}
	keys := []string{}
	if key != "" {
		keys = append(keys, key)
	}
	if err := a.Runner.SetKeys(ctx, v.RunnerID, keys); err != nil {
		return false, err
	}
	return a.Store.RecordExamAccess(ctx, v, "open")
}

// ExamSweepStore is the sweeper's storage (design 3.13, R58).
type ExamSweepStore interface {
	PickExamSweep(ctx context.Context, limit int) (repo.ExamSweepWork, bool, error)
	StartExamClockDue(ctx context.Context, d repo.ExamDue) (bool, error)
	ResumeExamDue(ctx context.Context, d repo.ExamDue) (bool, error)
	SubmitExamDue(ctx context.Context, d repo.ExamDue) (bool, error)
	OpenExamDefendDue(ctx context.Context, d repo.ExamDue) (bool, error)
	CloseExamDefend(ctx context.Context, d repo.ExamDue) (bool, error)
	PublishExam(ctx context.Context, d repo.ExamDue) (string, error)
	LoseExamDue(ctx context.Context, d repo.ExamDue) (bool, error)
}

var _ ExamSweepStore = (*repo.Store)(nil)

// ExamSweeper is the exam sweeper: clock start, auto-resume, deadline, defend close, publication and a lost
// machine, in that order, then the access sync on its own budget, each step guarded on the state it read.
type ExamSweeper struct {
	Store  ExamSweepStore
	Access *ExamAccess

	back rowBackoff
}

// rowBackoff skips a row whose step keeps failing, in memory: the first failure retries on the next pass, then the
// wait doubles up to examBackoffMax passes. A success forgets the row.
type rowBackoff struct {
	mu   sync.Mutex
	pass int64
	rows map[string]backoffRow
}

type backoffRow struct {
	fails   int
	retryAt int64
	seen    int64
}

func (b *rowBackoff) next() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.pass++
	for k, r := range b.rows {
		if r.seen < b.pass-4*examBackoffMax {
			delete(b.rows, k)
		}
	}
}

func (b *rowBackoff) held(key string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	r, ok := b.rows[key]
	return ok && b.pass < r.retryAt
}

// fail records a failure and returns how many in a row the row has had.
func (b *rowBackoff) fail(key string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.rows == nil {
		b.rows = map[string]backoffRow{}
	}
	r := b.rows[key]
	r.fails++
	skip := 0
	if r.fails >= 2 {
		skip = min(1<<min(r.fails-2, 8), examBackoffMax)
	}
	r.retryAt, r.seen = b.pass+1+int64(skip), b.pass
	b.rows[key] = r
	return r.fails
}

func (b *rowBackoff) ok(key string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.rows, key)
}

// ExamSweepResult counts what one pass moved, by step.
type ExamSweepResult struct {
	Skipped                                                                    bool // another task holds the lock
	Started, Resumed, Synced, Submitted, DefendOpened, Closed, Published, Lost int
}

// RunExamSweeper passes every examSweepEvery until ctx ends; a failed pass is logged and the next one tries again.
func RunExamSweeper(ctx context.Context, s *ExamSweeper) {
	t := time.NewTicker(examSweepEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if _, err := s.Pass(ctx); err != nil && ctx.Err() == nil {
			slog.Error("exam sweep failed", "error", err)
		}
	}
}

// Pass reads what is due under the class 7 lock, which it releases, and then works each row on its own: the database
// steps first, the access step last on its own time budget. A row that fails is logged and retried next pass (an
// access or publish row that keeps failing is skipped for a growing number of passes); nothing else waits on it. The
// error is the pick's; row errors are logged.
func (s *ExamSweeper) Pass(ctx context.Context) (ExamSweepResult, error) {
	base := repo.AsExamSweeper(ctx)
	pctx, cancel := context.WithTimeout(base, examSweepTimeout)
	defer cancel()
	var res ExamSweepResult
	s.back.next()
	work, locked, err := s.Store.PickExamSweep(pctx, examSweepBatch)
	if err != nil {
		return res, err
	}
	if !locked {
		res.Skipped = true
		return res, nil
	}
	each := func(c context.Context, step string, rows []repo.ExamDue, n *int, do func(repo.ExamDue) (bool, error)) {
		backed := step == "access" || step == "publish"
		for _, d := range rows {
			if c.Err() != nil {
				return
			}
			key := step + ":" + uuidText(d.Attempt)
			if backed && s.back.held(key) {
				continue
			}
			moved, err := do(d)
			if err != nil {
				if errors.Is(err, context.Canceled) {
					continue
				}
				level, fails := slog.LevelError, 1
				if backed {
					if fails = s.back.fail(key); fails > 1 {
						level = slog.LevelWarn
					}
				}
				slog.Log(c, level, "exam sweep step failed", "step", step, "attempt", uuidText(d.Attempt), "failures", fails, "error", err)
				continue
			}
			if backed {
				s.back.ok(key)
			}
			if moved {
				*n++
			}
		}
	}
	each(pctx, "clock", work.Start, &res.Started, func(d repo.ExamDue) (bool, error) { return s.Store.StartExamClockDue(pctx, d) })
	each(pctx, "resume", work.Resume, &res.Resumed, func(d repo.ExamDue) (bool, error) { return s.Store.ResumeExamDue(pctx, d) })
	each(pctx, "deadline", work.Deadline, &res.Submitted, func(d repo.ExamDue) (bool, error) { return s.Store.SubmitExamDue(pctx, d) })
	each(pctx, "defend_open", work.DefendOpen, &res.DefendOpened, func(d repo.ExamDue) (bool, error) { return s.Store.OpenExamDefendDue(pctx, d) })
	each(pctx, "defend", work.Defend, &res.Closed, func(d repo.ExamDue) (bool, error) { return s.Store.CloseExamDefend(pctx, d) })
	each(pctx, "publish", work.Publish, &res.Published, func(d repo.ExamDue) (bool, error) {
		state, err := s.Store.PublishExam(pctx, d)
		if err == nil && state == "" {
			slog.Debug("exam publish skipped, the attempt changed", "attempt", uuidText(d.Attempt))
		}
		return err == nil && state != "", err
	})
	each(pctx, "lost", work.Lost, &res.Lost, func(d repo.ExamDue) (bool, error) { return s.Store.LoseExamDue(pctx, d) })
	if s.Access != nil && len(work.Access) > 0 {
		actx, acancel := context.WithTimeout(base, examAccessTimeout)
		defer acancel()
		each(actx, "access", work.Access, &res.Synced, func(d repo.ExamDue) (bool, error) { return s.Access.Sync(actx, d) })
	}
	return res, nil
}
