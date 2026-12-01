package server

import (
	"time"

	"github.com/kibanyadev/dojo/internal/server/repo"
)

type labStep struct {
	ID    string `json:"id"`
	State string `json:"state"`
}

type labView struct {
	ID            string    `json:"id"`
	ItemID        string    `json:"item_id"`
	ItemTitle     string    `json:"item_title"`
	State         string    `json:"state"`
	QueuePosition *int64    `json:"queue_position"`
	FromPool      bool      `json:"from_pool"`
	Steps         []labStep `json:"steps"`
	CreatedAt     string    `json:"created_at"`
	ReadyAt       *string   `json:"ready_at"`
	ExpiresAt     *string   `json:"expires_at"`
	EndedAt       *string   `json:"ended_at"`
	EndReason     *string   `json:"end_reason"`
}

var labStepIDs = []string{"machine", "boot", "setup", "key"}

// labState is the learner's view of a machine state (design 3.11): destroyed is ended, and the
// pool states never belong to a learner.
func labState(s string) string {
	switch s {
	case "destroyed":
		return "ended"
	case "running", "paused", "checking":
		return "running"
	}
	return s
}

// labSteps draws the four steps from the step reached: done up to it, the next one active while the
// machine is being prepared (failed when the row failed), the rest waiting; a ready lab with no key
// on file skips the last.
func labSteps(state string, step string, keyed bool) []labStep {
	reached := -1
	for i, id := range labStepIDs {
		if id == step {
			reached = i
		}
	}
	out := make([]labStep, len(labStepIDs))
	for i, id := range labStepIDs {
		s := "waiting"
		switch {
		case state == "ready" || state == "running":
			s = "done"
			if id == "key" && !keyed {
				s = "skipped"
			}
		case i <= reached:
			s = "done"
		case i == reached+1 && state == "preparing":
			s = "active"
		case i == reached+1 && state == "failed":
			s = "failed"
		}
		out[i] = labStep{ID: id, State: s}
	}
	return out
}

func labObject(m repo.GetLabViewRow) labView {
	state := labState(m.State)
	v := labView{
		ID: uuidText(m.ID), ItemID: m.ItemID.String, ItemTitle: m.ItemTitle, State: state, FromPool: m.FromPool,
		Steps: labSteps(state, m.Step.String, m.KeyAuthorized), CreatedAt: m.CreatedAt.Time.UTC().Format(time.RFC3339),
		ReadyAt: timePtr(m.ReadyAt), EndedAt: timePtr(m.EndedAt), EndReason: textPtr(m.EndReason),
	}
	if state == "queued" {
		v.QueuePosition = &m.QueuePosition
	}
	if m.ReadyAt.Valid { // expires_at is shown only once ready
		v.ExpiresAt = timePtr(m.ExpiresAt)
	}
	return v
}
