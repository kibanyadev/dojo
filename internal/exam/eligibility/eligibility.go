// Package eligibility decides who can start a role exam (design 3.13, R60). It has no database import: the
// caller gathers the facts and every surface (L6, dojo exam check, the API) reads the same reasons.
package eligibility

import "time"

// Reason codes, in the order R60 lists the rules.
const (
	NotReady      = "exam_not_ready"
	Passed        = "passed"
	TicketsLeft   = "tickets_left"
	OpenAttempt   = "open_attempt"
	RetryWait     = "retry_wait"
	SupporterOnly = "supporter_only"
)

// Open is a learner's open attempt: Role is its role slug, OwnPreflight reports a preflight attempt of the role
// being checked, which Start needs and so never counts.
type Open struct {
	Role         string
	OwnPreflight bool
}

// Facts is what the rules read.
type Facts struct {
	Ready          bool // the role has an exam with a live variant
	Passed         bool // a role pass exists
	TicketsLeft    int  // tickets of the role not passed, revisit counting as passed
	TestOut        bool // the learner asked to skip the tickets rule
	TestOutAllowed bool // the exam allows it
	Open           *Open
	RetryAfter     *time.Time // the later of the latest published retry date and any tombstone's
	Advanced       bool
	Supporter      bool
	Now            time.Time
}

// Reason is one unmet rule. Count, Role and RetryAfter appear only on the codes that carry them.
type Reason struct {
	Code       string     `json:"code"`
	Count      int        `json:"count,omitempty"`
	Role       string     `json:"role,omitempty"`
	RetryAfter *time.Time `json:"retry_after,omitempty"`
}

// Check lists every unmet rule in R60's order; an eligible learner gets an empty, non-nil slice.
func Check(f Facts) []Reason {
	out := []Reason{}
	if !f.Ready {
		out = append(out, Reason{Code: NotReady})
	}
	if f.Passed {
		out = append(out, Reason{Code: Passed})
	}
	if f.TicketsLeft > 0 && (!f.TestOut || !f.TestOutAllowed) {
		out = append(out, Reason{Code: TicketsLeft, Count: f.TicketsLeft})
	}
	if f.Open != nil && !f.Open.OwnPreflight {
		out = append(out, Reason{Code: OpenAttempt, Role: f.Open.Role})
	}
	if f.RetryAfter != nil && f.RetryAfter.After(f.Now) {
		t := f.RetryAfter.UTC()
		out = append(out, Reason{Code: RetryWait, RetryAfter: &t})
	}
	if f.Advanced && !f.Supporter {
		out = append(out, Reason{Code: SupporterOnly})
	}
	return out
}

// Latest returns the later of two optional dates, nil when both are nil.
func Latest(a, b *time.Time) *time.Time {
	switch {
	case a == nil:
		return b
	case b == nil || a.After(*b):
		return a
	}
	return b
}
