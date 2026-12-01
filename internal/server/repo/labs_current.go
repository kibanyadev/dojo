package repo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// LabState is the learner's view of a machine state (design 3.11): destroyed is ended, and the pool
// states never belong to a learner.
func LabState(s string) string {
	switch s {
	case "destroyed":
		return "ended"
	case "running", "paused", "checking":
		return "running"
	}
	return s
}

// MachinePayload is the `machine` stream message (design 3.11): the row id and the learner's state,
// nothing else, so the page refetches GET /v1/labs/current.
func MachinePayload(id pgtype.UUID, state string) []byte {
	b, _ := json.Marshal(map[string]string{"event": "machine", "id": uuid.UUID(id.Bytes).String(), "state": LabState(state)})
	return b
}

// notifyMachine sends `event: machine` on the owner's channel inside tx, so it reaches the stream at commit.
func notifyMachine(ctx context.Context, tx pgx.Tx, learner, id pgtype.UUID, state string) error {
	if err := notifyLearner(ctx, tx, learner, MachinePayload(id, state)); err != nil {
		return fmt.Errorf("notify machine: %w", err)
	}
	return nil
}

// CurrentLab is the learner's active lab, else their newest ended or failed one from the last 10
// minutes; found is false when there is neither.
func (s *Store) CurrentLab(ctx context.Context, learner pgtype.UUID) (GetLabViewRow, bool, error) {
	id, err := s.q.GetCurrentLabID(ctx, learner)
	if errors.Is(err, pgx.ErrNoRows) {
		return GetLabViewRow{}, false, nil
	}
	if err != nil {
		return GetLabViewRow{}, false, fmt.Errorf("current lab: %w", err)
	}
	view, err := s.q.GetLabView(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) { // the row went between the two reads (pruned)
		return GetLabViewRow{}, false, nil
	}
	if err != nil {
		return GetLabViewRow{}, false, fmt.Errorf("read lab: %w", err)
	}
	return view, true, nil
}
