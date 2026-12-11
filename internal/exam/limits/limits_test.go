package limits_test

import (
	"testing"
	"time"

	"github.com/kibanyadev/dojo/internal/exam/limits"
)

// The backstop is the sum of the longest an exam machine can legitimately live (R53). Widening a
// validation bound without the backstop must fail here.
func TestBackstopCoversTheValidationBounds(t *testing.T) {
	longestShift := time.Duration(float64(limits.MaxDurationMinutes) * limits.MaxTimeFactor * float64(time.Minute))
	longestPause := time.Duration(limits.MaxPauseMinutes) * time.Minute
	sum := limits.WarmLifetime + limits.PreparingCap + limits.UnconnectedWait +
		longestShift + longestPause + limits.PostDeadlineCap + limits.Margin
	if sum != limits.Backstop {
		t.Errorf("sum of the bounds = %s, Backstop = %s", sum, limits.Backstop)
	}
	if want := 9*time.Hour + 15*time.Minute; limits.Backstop != want {
		t.Errorf("Backstop = %s, want %s", limits.Backstop, want)
	}
}

func TestBoundsAreOrdered(t *testing.T) {
	if limits.MinDurationMinutes < 1 || limits.MinDurationMinutes > limits.MaxDurationMinutes {
		t.Errorf("duration bounds %d..%d", limits.MinDurationMinutes, limits.MaxDurationMinutes)
	}
	if limits.MinPauseMinutes < 0 || limits.MinPauseMinutes > limits.MaxPauseMinutes {
		t.Errorf("pause bounds %d..%d", limits.MinPauseMinutes, limits.MaxPauseMinutes)
	}
	if limits.MaxTimeFactor < 1 {
		t.Errorf("MaxTimeFactor = %v", limits.MaxTimeFactor)
	}
}

// An answer box holds at most MaxAnswerChars characters (the column's CHECK, migration 00038), and its body at most
// MaxAnswerBytes: the byte bound is the binding one for text with many multi-byte characters (R80).
func TestAnswerBoundsFit(t *testing.T) {
	if limits.MaxAnswerChars != 20000 {
		t.Errorf("MaxAnswerChars = %d, the exam_artifacts CHECK is 20000", limits.MaxAnswerChars)
	}
	if limits.MaxAnswerBytes != 24576 || limits.MaxAnswerBytes >= limits.MaxAnswerChars*4 {
		t.Errorf("MaxAnswerBytes = %d", limits.MaxAnswerBytes)
	}
}
