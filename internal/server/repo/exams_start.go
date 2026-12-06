package repo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kibanyadev/dojo/internal/exam/eligibility"
)

var (
	// ErrLabActive is an exam Start while the learner holds a hosted lab (R61).
	ErrLabActive = errors.New("a hosted lab is active")
	// ErrExamOpen is a lab start while the learner's attempt is preparing, running or paused (R61).
	ErrExamOpen = errors.New("an exam is open")
	// ErrExamFull is an exam Start with no slot to admit it (R51); nothing is written.
	ErrExamFull = errors.New("no exam machine is free")
)

// ExamSnapshot is what an attempt was given at its first Start (R67), stored in exam_attempts.def_snapshot. Everything
// after Start reads it, never the live catalog.
type ExamSnapshot struct {
	CatalogVersion string              `json:"catalog_version"`
	DurationS      int32               `json:"duration_s"`
	PauseS         int32               `json:"pause_s"`
	PassItems      int16               `json:"pass_items"`
	Parts          json.RawMessage     `json:"parts"`
	Items          []ExamSnapshotItem  `json:"items"`
	Variant        ExamSnapshotVariant `json:"variant"`
}

// ExamSnapshotItem is one scored item of the exam, in order.
type ExamSnapshotItem struct {
	Code  string `json:"code"`
	Kind  string `json:"kind"`
	Part  string `json:"part"`
	Title string `json:"title"`
}

// ExamSnapshotVariant is the drawn work day: its parts, defend questions and bundle. The rubrics are not here (R67).
type ExamSnapshotVariant struct {
	ID             string          `json:"id"`
	CatalogVersion string          `json:"catalog_version"`
	Parts          json.RawMessage `json:"parts"`
	Defend         json.RawMessage `json:"defend"`
	BundleKey      string          `json:"bundle_key"`
	BundleSHA256   string          `json:"bundle_sha256"`
	BundleBytes    int32           `json:"bundle_bytes"`
}

// startVariantTries bounds the redraws when a catalog load changes the drawn variant before the attempt update
// commits (the copy trigger refuses with serialization_failure, issue 367).
const startVariantTries = 3

func isVariantChanged(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "40001"
}

// StartExam is POST /v1/exams/current/start (R50, R51, R60, R61, R67). The learner row is locked first, then the
// attempt, then the admission lock (4, 0), then the machine insert: the lock order of every exam transaction.
// The attempt must be in preflight (ErrNotPreflight otherwise); every rule of R60 is checked again
// (*ExamNotEligibleError); a held hosted lab is ErrLabActive and a full pool ErrExamFull, both before anything is
// written. The first Start draws the variant (R49) and writes its snapshot with the move to preparing; a Start
// after R50 keeps both.
func (s *Store) StartExam(ctx context.Context, learner pgtype.UUID) (ExamAttemptView, error) {
	var err error
	for try := 0; try < startVariantTries; try++ {
		if err = s.startExam(ctx, learner); !isVariantChanged(err) {
			break
		}
	}
	if err != nil {
		return ExamAttemptView{}, err
	}
	return s.readExamAttempt(ctx, learner)
}

func (s *Store) startExam(ctx context.Context, learner pgtype.UUID) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := s.q.WithTx(tx)

	extra, err := q.LockLearnerForExam(ctx, learner)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrLearnerGone
	}
	if err != nil {
		return fmt.Errorf("lock learner: %w", err)
	}
	l, err := q.GetLearnerByID(ctx, learner)
	if err != nil {
		return fmt.Errorf("load learner: %w", err)
	}
	a, err := q.LockOpenExamAttemptDetail(ctx, learner)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && a.State != "preflight") {
		return ErrNotPreflight
	}
	if err != nil {
		return fmt.Errorf("lock attempt: %w", err)
	}
	role, def, err := examRole(ctx, q, l.OrgID, a.RoleSlug)
	if err != nil {
		return err
	}
	f, err := examFacts(ctx, tx, q, l, role, def, a.TestOut)
	if err != nil {
		return err
	}
	if reasons := eligibility.Check(f); len(reasons) > 0 {
		return &ExamNotEligibleError{Reasons: reasons}
	}

	if err := q.LockMachineAdmission(ctx); err != nil {
		return fmt.Errorf("lock admission: %w", err)
	}
	switch _, err := q.GetActiveLab(ctx, learner); {
	case err == nil:
		return ErrLabActive
	case !errors.Is(err, pgx.ErrNoRows):
		return fmt.Errorf("active lab: %w", err)
	}
	warm, hasWarm, err := admitExam(ctx, q, a.ID)
	if err != nil {
		return err
	}

	if a.VariantID.Valid {
		err = q.StartExamAttemptAgain(ctx, StartExamAttemptAgainParams{ID: a.ID, ExtraTime: extra})
	} else {
		err = s.startExamFirst(ctx, q, l, a.ID, role.ID, extra)
	}
	if err != nil {
		return err
	}
	if err := placeExamMachine(ctx, q, l, a.ID, warm, hasWarm); err != nil {
		return err
	}
	if err := notifyExam(ctx, tx, l.ID, a.ID, "preparing"); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// admitExam is the admission of an exam Start (R51, R52), under the class 4 lock: exams in use under the slots, then
// either a usable warm exam row, claimed here and absorbed with no other check, or a free slot with the ceiling not
// reached. A previous machine of the attempt that is still being destroyed holds the slot, so the answer is the
// same as for a full pool.
func admitExam(ctx context.Context, q *Queries, attempt pgtype.UUID) (warm ClaimWarmExamRow, hasWarm bool, err error) {
	holds, err := q.ExamAttemptHoldsMachine(ctx, attempt)
	if err != nil {
		return warm, false, fmt.Errorf("attempt machine: %w", err)
	}
	if holds {
		return warm, false, ErrExamFull
	}
	load, err := q.CountMachineLoad(ctx)
	if err != nil {
		return warm, false, fmt.Errorf("count machines: %w", err)
	}
	slots := flagInt(ctx, q, "max_exam_machines")
	if load.ExamsInUse >= slots {
		return warm, false, ErrExamFull
	}
	switch warm, err = q.ClaimWarmExam(ctx); {
	case err == nil:
		return warm, true, nil
	case !errors.Is(err, pgx.ErrNoRows):
		return warm, false, fmt.Errorf("claim warm exam: %w", err)
	}
	if freeExamSlots(slots, load.ExamsInUse, load.ExamPool) == 0 || load.Held >= flagInt(ctx, q, "max_concurrent_machines") {
		return warm, false, ErrExamFull
	}
	return warm, false, nil
}

// placeExamMachine writes the attempt's machine row: a fresh one with its own runner id, or the absorbed pool row's
// instance moved in (R52), after which the pool row is gone and the exam total is unchanged.
func placeExamMachine(ctx context.Context, q *Queries, l Learner, attempt pgtype.UUID, warm ClaimWarmExamRow, hasWarm bool) error {
	if !hasWarm {
		if _, err := q.InsertExamMachine(ctx, InsertExamMachineParams{OrgID: l.OrgID, LearnerID: l.ID, AttemptID: attempt,
			RunnerID: pgtype.UUID{Bytes: uuid.Must(uuid.NewV7()), Valid: true}}); err != nil {
			return fmt.Errorf("insert machine: %w", err)
		}
		return nil
	}
	id, err := q.InsertExamMachineFromPool(ctx, InsertExamMachineFromPoolParams{OrgID: l.OrgID, LearnerID: l.ID, AttemptID: attempt})
	if err != nil {
		return fmt.Errorf("insert machine: %w", err)
	}
	return absorbWarm(ctx, q, ClaimWarmMachineRow(warm), id)
}

// startExamFirst draws the variant (R49) and writes it with the snapshot (R67) and the move to preparing. The def is
// read after the draw and the items, so a load that committed since the eligibility read cannot leave old def values
// beside the new variant; the copy trigger refuses what a load changes after this (issues 367, 396).
func (s *Store) startExamFirst(ctx context.Context, q *Queries, l Learner, attempt, role pgtype.UUID, extra bool) error {
	v, err := q.DrawExamVariant(ctx, DrawExamVariantParams{RoleID: role, LearnerID: l.ID})
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrExamNotFound
	}
	if err != nil {
		return fmt.Errorf("draw variant: %w", err)
	}
	items, err := q.ListExamItems(ctx, role)
	if err != nil {
		return fmt.Errorf("list exam items: %w", err)
	}
	def, err := q.GetExamDef(ctx, role)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrExamNotFound
	}
	if err != nil {
		return fmt.Errorf("read exam def: %w", err)
	}
	snap := ExamSnapshot{CatalogVersion: def.CatalogVersion, DurationS: def.DurationS, PauseS: def.PauseS, PassItems: def.PassItems,
		Parts: def.Parts, Items: make([]ExamSnapshotItem, len(items)),
		Variant: ExamSnapshotVariant{ID: v.ID, CatalogVersion: v.CatalogVersion, Parts: v.Parts, Defend: v.Defend,
			BundleKey: v.BundleKey, BundleSHA256: v.BundleSha256, BundleBytes: v.BundleBytes}}
	for i, it := range items {
		snap.Items[i] = ExamSnapshotItem(it)
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		return fmt.Errorf("snapshot: %w", err)
	}
	if err := q.StartExamAttemptFirst(ctx, StartExamAttemptFirstParams{ID: attempt, VariantID: pgtype.Text{String: v.ID, Valid: true},
		DefSnapshot: raw, DefVersion: pgtype.Text{String: def.CatalogVersion, Valid: true}, ExtraTime: extra}); err != nil {
		return fmt.Errorf("start attempt: %w", err)
	}
	return nil
}
