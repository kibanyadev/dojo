// Package score is the scoring seam of an exam attempt (technical design 3.13, R44): the Scorer interface, the
// Attempt it reads and the item results it returns. It imports no database package; the worker builds the Attempt.
package score

import (
	"context"
	"encoding/json"
	"time"
)

// Attempt is what a scorer gets. Items are the snapshot's, in order; Rubrics and Answers are keyed by rubric item code
// and a missing answer is no answer. The rubrics are read by a scorer only and never reach a learner or a log.
type Attempt struct {
	ID, LearnerID, RoleID, VariantID string
	SubmittedAt                      time.Time
	PassItems                        int
	Items                            []Item
	Rubrics                          map[string][]Criterion
	Answers                          map[string]string
	Bundle                           Bundle
	DiskID                           string // the attempt's detached evidence disk; empty when none
	Machine                          *Machine
}

// Item is one scored item of the exam.
type Item struct {
	Code, Kind, Part, Title string
	Message                 string // the message of the item's part, the review prompt of a rubric item (R80)
}

// Criterion is one line of a rubric item's rubric.
type Criterion struct {
	ID, Text string
	Required bool
}

// Bundle names the variant's exam bundle; its checks/ tree lives in it (M6b).
type Bundle struct {
	Key, SHA256 string
	Bytes       int64
}

// Machine is the attempt's machine while it is kept for the checker (M6b); nil when none is left.
type Machine struct{ ID, RunnerID, InstanceID string }

// ItemResult is one scored item. RubricResult and InternalOutput are for operators; the learner sees LearnerSummary.
type ItemResult struct {
	Code           string
	Passed         bool
	RubricResult   json.RawMessage
	LearnerSummary string
	InternalOutput string
}

// Scorer scores every item of an attempt, or fails as a whole so the worker retries it.
type Scorer interface {
	Score(ctx context.Context, a Attempt) ([]ItemResult, error)
}

// Passed counts the passed items.
func Passed(rs []ItemResult) int {
	n := 0
	for _, r := range rs {
		if r.Passed {
			n++
		}
	}
	return n
}
