package repo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kibanyadev/dojo/internal/exam/eligibility"
)

// Exam errors the routes map to answers (design 3.13).
var (
	// ErrExamNotFound is a role slug that is no role, or a role with no exam (has_exam false).
	ErrExamNotFound = errors.New("exam not found")
	// ErrNotPreflight is a preflight report with no attempt in preflight.
	ErrNotPreflight = errors.New("no attempt in preflight")
	// ErrExamStarted is a cancel of an attempt past preparing.
	ErrExamStarted = errors.New("exam started")
	// ErrExamAttemptGone is an attempt that was there a moment ago and is not now (a concurrent cancel).
	ErrExamAttemptGone = errors.New("exam attempt gone")
)

// ExamNotEligibleError carries every unmet rule of a refused attempt (R60).
type ExamNotEligibleError struct{ Reasons []eligibility.Reason }

func (e *ExamNotEligibleError) Error() string { return "exam not eligible" }

// ExamPayload is the `exam` stream message (design 3.13): the attempt id and its state, so the page refetches
// GET /v1/exams/current. A canceled attempt no longer exists and is announced as `canceled`.
func ExamPayload(id pgtype.UUID, state string) []byte {
	b, _ := json.Marshal(map[string]string{"event": "exam", "id": uuid.UUID(id.Bytes).String(), "state": state})
	return b
}

func notifyExam(ctx context.Context, tx pgx.Tx, learner, id pgtype.UUID, state string) error {
	if err := notifyLearner(ctx, tx, learner, ExamPayload(id, state)); err != nil {
		return fmt.Errorf("notify exam: %w", err)
	}
	return nil
}

// ExamRef names a learner's current attempt.
type ExamRef struct {
	ID    pgtype.UUID
	State string
}

// ExamRules is everything the rules object of GET /v1/exams/{role} draws.
type ExamRules struct {
	Role       GetExamRoleRow
	Def        *GetExamDefRow // nil when the role has no exam def loaded
	Items      int
	Ready      bool
	TimeFactor float64
	Passed     bool
	Reasons    []eligibility.Reason
	Current    *ExamRef // the learner's current attempt, only when it is of this role
}

// examFacts gathers what R60 reads for one learner and role. testOut is the learner's request to skip the tickets.
func examFacts(ctx context.Context, db DBTX, q *Queries, l Learner, role GetExamRoleRow, def *GetExamDefRow, testOut bool) (eligibility.Facts, error) {
	f := eligibility.Facts{Now: time.Now(), Advanced: role.Advanced, Supporter: planOf(ctx, db, l.ID) == "supporter", TestOut: testOut}
	if def != nil {
		f.TestOutAllowed = def.TestOut
		live, err := q.CountLiveExamVariants(ctx, role.ID)
		if err != nil {
			return f, fmt.Errorf("count variants: %w", err)
		}
		f.Ready = live > 0
	}
	var err error
	if f.Passed, err = q.HasRolePass(ctx, HasRolePassParams{LearnerID: l.ID, RoleID: role.ID}); err != nil {
		return f, fmt.Errorf("role pass: %w", err)
	}
	left, err := q.CountTicketsLeft(ctx, CountTicketsLeftParams{RoleID: role.ID, LearnerID: l.ID})
	if err != nil {
		return f, fmt.Errorf("count tickets: %w", err)
	}
	f.TicketsLeft = int(left)
	open, err := q.GetOpenExamAttempt(ctx, l.ID)
	switch {
	case err == nil:
		f.Open = &eligibility.Open{Role: open.RoleSlug, OwnPreflight: open.RoleSlug == role.Slug && open.State == "preflight"}
	case !errors.Is(err, pgx.ErrNoRows):
		return f, fmt.Errorf("open attempt: %w", err)
	}
	var published *time.Time
	switch at, err := q.GetLatestExamRetryAfter(ctx, GetLatestExamRetryAfterParams{LearnerID: l.ID, RoleID: role.ID}); {
	case err == nil && at.Valid:
		published = &at.Time
	case err != nil && !errors.Is(err, pgx.ErrNoRows):
		return f, fmt.Errorf("retry date: %w", err)
	}
	var tomb *time.Time
	switch at, err := q.GetExamTombstoneRetryAfter(ctx, GetExamTombstoneRetryAfterParams{GithubID: l.GithubID, RoleID: role.ID}); {
	case err == nil && at.Valid:
		tomb = &at.Time
	case err != nil && !errors.Is(err, pgx.ErrNoRows):
		return f, fmt.Errorf("tombstone: %w", err)
	}
	f.RetryAfter = eligibility.Latest(published, tomb)
	return f, nil
}

// examRole reads an exam role of the learner's org: a slug that is no role there or has no exam is ErrExamNotFound.
func examRole(ctx context.Context, q *Queries, org pgtype.UUID, slug string) (GetExamRoleRow, *GetExamDefRow, error) {
	role, err := q.GetExamRole(ctx, GetExamRoleParams{Slug: slug, OrgID: org})
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !role.HasExam) {
		return role, nil, ErrExamNotFound
	}
	if err != nil {
		return role, nil, fmt.Errorf("read role: %w", err)
	}
	def, err := q.GetExamDef(ctx, role.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return role, nil, nil
	}
	if err != nil {
		return role, nil, fmt.Errorf("read exam def: %w", err)
	}
	return role, &def, nil
}

// ExamRules reads the rules object of a role for the learner.
func (s *Store) ExamRules(ctx context.Context, learner pgtype.UUID, slug string) (ExamRules, error) {
	l, err := s.q.GetLearnerByID(ctx, learner)
	if errors.Is(err, pgx.ErrNoRows) {
		return ExamRules{}, ErrLearnerGone
	}
	if err != nil {
		return ExamRules{}, fmt.Errorf("load learner: %w", err)
	}
	role, def, err := examRole(ctx, s.q, l.OrgID, slug)
	if err != nil {
		return ExamRules{}, err
	}
	cur, curErr := s.q.GetCurrentExamAttempt(ctx, learner)
	if curErr != nil && !errors.Is(curErr, pgx.ErrNoRows) {
		return ExamRules{}, fmt.Errorf("current attempt: %w", curErr)
	}
	// An open test out preflight of this role skips the tickets rule here exactly as Start does for it (R60).
	testOut := curErr == nil && cur.RoleSlug == slug && cur.State == "preflight" && cur.TestOut
	f, err := examFacts(ctx, s.pool, s.q, l, role, def, testOut)
	if err != nil {
		return ExamRules{}, err
	}
	out := ExamRules{Role: role, Def: def, Ready: f.Ready, Passed: f.Passed, Reasons: eligibility.Check(f), TimeFactor: timeFactor(l.ExtraTime)}
	if def != nil {
		items, err := s.q.ListExamItems(ctx, role.ID)
		if err != nil {
			return ExamRules{}, fmt.Errorf("list exam items: %w", err)
		}
		out.Items = len(items)
	}
	if curErr == nil && cur.RoleSlug == slug {
		out.Current = &ExamRef{ID: cur.ID, State: cur.State}
	}
	return out, nil
}

// timeFactor is what a Start would copy (R54).
func timeFactor(extra bool) float64 {
	if extra {
		return 1.5
	}
	return 1
}

// StartExamPreflightParams is one POST /v1/exams/{role}/attempts.
type StartExamPreflightParams struct {
	LearnerID pgtype.UUID
	Role      string
	TestOut   bool
}

// StartExamPreflightResult is the attempt and whether this call made it (201) or found it open (200).
type StartExamPreflightResult struct {
	Attempt ExamAttemptView
	Created bool
}

// StartExamPreflight opens the learner's preflight attempt for a role (R50, R60). The learner row is locked first, so
// two calls never race past the one-open-attempt index. An open attempt of this role is returned as it is;
// anything else must pass every rule of R60 or the call is an *ExamNotEligibleError carrying all of them.
func (s *Store) StartExamPreflight(ctx context.Context, p StartExamPreflightParams) (StartExamPreflightResult, error) {
	res, err := s.startExamPreflight(ctx, p)
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Code == "23505" && pg.ConstraintName == "exam_attempts_one_open_idx" {
		// Another writer took the learner's one open slot without our lock: answer from what is there now.
		return s.openExamResult(ctx, p)
	}
	return res, err
}

func (s *Store) openExamResult(ctx context.Context, p StartExamPreflightParams) (StartExamPreflightResult, error) {
	open, err := s.q.GetOpenExamAttempt(ctx, p.LearnerID)
	if err != nil {
		return StartExamPreflightResult{}, fmt.Errorf("open attempt: %w", err)
	}
	if open.RoleSlug != p.Role {
		return StartExamPreflightResult{}, &ExamNotEligibleError{Reasons: []eligibility.Reason{{Code: eligibility.OpenAttempt, Role: open.RoleSlug}}}
	}
	v, err := s.readExamAttempt(ctx, p.LearnerID)
	if err != nil {
		return StartExamPreflightResult{}, err
	}
	return StartExamPreflightResult{Attempt: v}, nil
}

func (s *Store) startExamPreflight(ctx context.Context, p StartExamPreflightParams) (StartExamPreflightResult, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return StartExamPreflightResult{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := s.q.WithTx(tx)

	if _, err := q.LockLearnerForExam(ctx, p.LearnerID); errors.Is(err, pgx.ErrNoRows) {
		return StartExamPreflightResult{}, ErrLearnerGone
	} else if err != nil {
		return StartExamPreflightResult{}, fmt.Errorf("lock learner: %w", err)
	}
	l, err := q.GetLearnerByID(ctx, p.LearnerID)
	if err != nil {
		return StartExamPreflightResult{}, fmt.Errorf("load learner: %w", err)
	}
	role, def, err := examRole(ctx, q, l.OrgID, p.Role)
	if err != nil {
		return StartExamPreflightResult{}, err
	}
	if open, err := q.GetOpenExamAttempt(ctx, l.ID); err == nil && open.RoleSlug == p.Role {
		// Nothing is written: end the tx first so the read below does not hold a second pool connection.
		_ = tx.Rollback(ctx)
		v, err := s.readExamAttempt(ctx, l.ID)
		if err != nil {
			return StartExamPreflightResult{}, err
		}
		return StartExamPreflightResult{Attempt: v}, nil
	} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return StartExamPreflightResult{}, fmt.Errorf("open attempt: %w", err)
	}
	f, err := examFacts(ctx, tx, q, l, role, def, p.TestOut)
	if err != nil {
		return StartExamPreflightResult{}, err
	}
	if reasons := eligibility.Check(f); len(reasons) > 0 {
		return StartExamPreflightResult{}, &ExamNotEligibleError{Reasons: reasons}
	}
	id, err := q.InsertExamAttempt(ctx, InsertExamAttemptParams{OrgID: l.OrgID, LearnerID: l.ID, RoleID: role.ID, TestOut: p.TestOut && f.TestOutAllowed})
	if err != nil {
		return StartExamPreflightResult{}, fmt.Errorf("insert attempt: %w", err)
	}
	if err := notifyExam(ctx, tx, l.ID, id, "preflight"); err != nil {
		return StartExamPreflightResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return StartExamPreflightResult{}, fmt.Errorf("commit: %w", err)
	}
	v, err := s.readExamAttempt(ctx, l.ID)
	if err != nil {
		return StartExamPreflightResult{}, err
	}
	return StartExamPreflightResult{Attempt: v, Created: true}, nil
}

// readExamAttempt reads the learner's current attempt after a write; none is ErrExamAttemptGone.
func (s *Store) readExamAttempt(ctx context.Context, learner pgtype.UUID) (ExamAttemptView, error) {
	v, found, err := s.CurrentExamAttempt(ctx, learner)
	if err != nil {
		return ExamAttemptView{}, fmt.Errorf("read attempt: %w", err)
	}
	if !found {
		return ExamAttemptView{}, ErrExamAttemptGone
	}
	return v, nil
}

// ExamAttemptView is the current attempt with what its object needs beyond the row. Checks is set in preflight.
type ExamAttemptView struct {
	Row     GetCurrentExamAttemptRow
	Checks  *ExamServerChecks
	Machine *ExamMachine    // set from preparing until the machine ends
	Work    *ExamWork       // set while the attempt is running
	Defend  *ExamDefend     // set while the attempt is submitted or in grade_pending
	Result  *ExamResult     // set once the attempt is published or appealed
	Appeal  *ExamAppealView // set when a published or appealed attempt has one
	MinCLI  string          // min_cli_version, "0.0.0" when unset or malformed
}

// ExamServerChecks are the preflight lines the server computes on read (R60): each blocks Start while false.
type ExamServerChecks struct{ Rules, HostedLab, ExamSlot bool }

// CurrentExamAttempt is the learner's current attempt; found is false when there is none.
func (s *Store) CurrentExamAttempt(ctx context.Context, learner pgtype.UUID) (ExamAttemptView, bool, error) {
	row, err := s.q.GetCurrentExamAttempt(ctx, learner)
	if errors.Is(err, pgx.ErrNoRows) {
		return ExamAttemptView{}, false, nil
	}
	if err != nil {
		return ExamAttemptView{}, false, fmt.Errorf("current attempt: %w", err)
	}
	v := ExamAttemptView{Row: row, MinCLI: s.minCLIVersion(ctx)}
	if row.State == "preflight" {
		if v.Checks, err = s.examServerChecks(ctx, learner, row); err != nil {
			return ExamAttemptView{}, false, err
		}
	}
	switch row.State {
	case "preparing", "running", "paused":
		if v.Machine, err = s.examMachine(ctx, row.ID); err != nil {
			return ExamAttemptView{}, false, err
		}
	}
	if row.State == "running" {
		if v.Work, err = s.examWork(ctx, row.ID); err != nil {
			return ExamAttemptView{}, false, err
		}
	}
	if row.State == "submitted" || row.State == "grade_pending" {
		if v.Defend, err = s.examDefend(ctx, row.ID); err != nil {
			return ExamAttemptView{}, false, err
		}
	}
	if row.State == "published" || row.State == "appealed" {
		if v.Result, err = s.examResult(ctx, row.ID); err != nil {
			return ExamAttemptView{}, false, err
		}
		if v.Appeal, err = s.examAppeal(ctx, row.ID); err != nil {
			return ExamAttemptView{}, false, err
		}
	}
	return v, true, nil
}

func (s *Store) minCLIVersion(ctx context.Context) string {
	raw, err := s.q.GetSystemFlag(ctx, "min_cli_version")
	var v string
	if err != nil || json.Unmarshal(raw, &v) != nil || v == "" {
		return "0.0.0"
	}
	return v
}

// examServerChecks computes the three lines that block Start. A missing or malformed flag reads as closed.
func (s *Store) examServerChecks(ctx context.Context, learner pgtype.UUID, row GetCurrentExamAttemptRow) (*ExamServerChecks, error) {
	l, err := s.q.GetLearnerByID(ctx, learner)
	if err != nil {
		return nil, fmt.Errorf("load learner: %w", err)
	}
	role, def, err := examRole(ctx, s.q, l.OrgID, row.RoleSlug)
	if err != nil {
		return nil, err
	}
	f, err := examFacts(ctx, s.pool, s.q, l, role, def, row.TestOut)
	if err != nil {
		return nil, err
	}
	c := &ExamServerChecks{Rules: len(eligibility.Check(f)) == 0}
	switch _, err := s.q.GetActiveLab(ctx, learner); {
	case errors.Is(err, pgx.ErrNoRows):
		c.HostedLab = true
	case err != nil:
		return nil, fmt.Errorf("active lab: %w", err)
	}
	if c.ExamSlot, err = examSlotFree(ctx, s.q); err != nil {
		return nil, err
	}
	// After R50 the attempt's previous machine holds its slot until the destroy ends, and Start answers exam_full.
	if c.ExamSlot {
		var stopping bool
		if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM machines WHERE attempt_id = $1 AND state = 'stopping')`, row.ID).Scan(&stopping); err != nil {
			return nil, fmt.Errorf("attempt machine: %w", err)
		}
		c.ExamSlot = !stopping
	}
	return c, nil
}

// examSlotFree reports whether an exam Start would be admitted now (R51): exams in use under the slots, and either
// a usable warm exam row or a free slot with the ceiling not reached. It reads without the class 4 lock, so it is
// advice; Start decides under the lock.
func examSlotFree(ctx context.Context, q *Queries) (bool, error) {
	load, err := q.CountMachineLoad(ctx)
	if err != nil {
		return false, fmt.Errorf("count machines: %w", err)
	}
	slots := flagInt(ctx, q, "max_exam_machines")
	if load.ExamsInUse >= slots {
		return false, nil
	}
	warm, err := q.CountUsableWarmExam(ctx)
	if err != nil {
		return false, fmt.Errorf("count warm exams: %w", err)
	}
	return warm > 0 || (freeExamSlots(slots, load.ExamsInUse, load.ExamPool) > 0 && load.Held < flagInt(ctx, q, "max_concurrent_machines")), nil
}

// ExamPreflightReport is the CLI's last report (PUT /v1/exams/current/preflight).
type ExamPreflightReport struct {
	CLIVersion string `json:"cli_version"`
	SSH        string `json:"ssh"`
	LocalLab   bool   `json:"local_lab"`
	ReportedAt string `json:"reported_at"`
}

// PutExamPreflightParams is one report. Key is the validated public key of a bearer call; CLIToken is that call's token.
type PutExamPreflightParams struct {
	LearnerID pgtype.UUID
	Report    ExamPreflightReport
	CLIToken  pgtype.UUID
	Key       string
}

// PutExamPreflight stores the report on the learner's preflight attempt and the key on the calling token (R10). Any
// other state, or no attempt, is ErrNotPreflight.
func (s *Store) PutExamPreflight(ctx context.Context, p PutExamPreflightParams) (ExamAttemptView, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return ExamAttemptView{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := s.q.WithTx(tx)
	if _, err := q.LockLearnerForExam(ctx, p.LearnerID); errors.Is(err, pgx.ErrNoRows) {
		return ExamAttemptView{}, ErrLearnerGone
	} else if err != nil {
		return ExamAttemptView{}, fmt.Errorf("lock learner: %w", err)
	}
	a, err := q.LockOpenExamAttempt(ctx, p.LearnerID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && a.State != "preflight") {
		return ExamAttemptView{}, ErrNotPreflight
	}
	if err != nil {
		return ExamAttemptView{}, fmt.Errorf("lock attempt: %w", err)
	}
	raw, _ := json.Marshal(p.Report)
	if err := q.SetExamPreflight(ctx, SetExamPreflightParams{ID: a.ID, Preflight: raw}); err != nil {
		return ExamAttemptView{}, fmt.Errorf("store report: %w", err)
	}
	if p.Key != "" && p.CLIToken.Valid {
		if err := q.StoreCLIKey(ctx, StoreCLIKeyParams{ID: p.CLIToken, LearnerID: p.LearnerID, Key: pgtype.Text{String: p.Key, Valid: true}}); err != nil {
			return ExamAttemptView{}, fmt.Errorf("store key: %w", err)
		}
	}
	if err := notifyExam(ctx, tx, p.LearnerID, a.ID, "preflight"); err != nil {
		return ExamAttemptView{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return ExamAttemptView{}, fmt.Errorf("commit: %w", err)
	}
	return s.readExamAttempt(ctx, p.LearnerID)
}

// CancelExam cancels the learner's preflight or preparing attempt (R50) and reports whether there was one. A preparing
// attempt goes back to preflight first, and its machine, locked after the attempt, to stopping with canceled; the row
// is then deleted. Any later state is ErrExamStarted.
func (s *Store) CancelExam(ctx context.Context, learner pgtype.UUID) (bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := s.q.WithTx(tx)
	if _, err := q.LockLearnerForExam(ctx, learner); errors.Is(err, pgx.ErrNoRows) {
		return false, ErrLearnerGone
	} else if err != nil {
		return false, fmt.Errorf("lock learner: %w", err)
	}
	a, err := q.LockOpenExamAttempt(ctx, learner)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("lock attempt: %w", err)
	}
	switch a.State {
	case "preflight":
	case "preparing":
		if err := q.SetExamAttemptPreflightState(ctx, a.ID); err != nil {
			return false, fmt.Errorf("back to preflight: %w", err)
		}
		if err := q.StopExamMachineCanceled(ctx, a.ID); err != nil {
			return false, fmt.Errorf("stop machine: %w", err)
		}
	default:
		return false, ErrExamStarted
	}
	if err := q.DeleteExamAttempt(ctx, a.ID); err != nil {
		return false, fmt.Errorf("delete attempt: %w", err)
	}
	if err := notifyExam(ctx, tx, learner, a.ID, "canceled"); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit: %w", err)
	}
	return true, nil
}
