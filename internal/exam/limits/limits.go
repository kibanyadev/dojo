// Package limits holds the numbers the exam content bounds and the runner's exam backstop share
// (docs/technical-design.md, R53). It imports nothing, so the catalog and the runner can both use it.
package limits

import "time"

// Bounds on exam.yaml, in minutes.
const (
	MinDurationMinutes = 30
	MaxDurationMinutes = 240
	MinPauseMinutes    = 0
	MaxPauseMinutes    = 30
)

// MaxTimeFactor is the extra-time multiplier (learners.extra_time).
const MaxTimeFactor = 1.5

// The parts of an exam machine's longest life.
const (
	WarmLifetime    = time.Hour
	PreparingCap    = 10 * time.Minute
	UnconnectedWait = 15 * time.Minute
	PostDeadlineCap = time.Hour
	Margin          = 20 * time.Minute
)

// Backstop is the age past which the runner destroys any exam instance: the sum of the parts above
// plus the longest shift (MaxDurationMinutes x MaxTimeFactor) and the longest pause.
const Backstop = 9*time.Hour + 15*time.Minute

// Bounds on one answer box (exam_artifacts.body): characters, and bytes of the saved text.
const (
	MaxAnswerChars = 20000
	MaxAnswerBytes = 24576
)

// Bounds on one defend answer (exam_defense.answer): characters, and bytes of the saved text.
const (
	MaxDefendChars = 2000
	MaxDefendBytes = 8 << 10
)

// The exam rubric review's own caps (R80): estimated input tokens (ai.EstimateTokens) and reply tokens.
const (
	ExamReviewInputTokens  = 15000
	ExamReviewOutputTokens = 5500
)
