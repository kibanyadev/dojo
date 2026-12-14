package limits_test

import (
	"strings"
	"testing"

	"github.com/kibanyadev/dojo/internal/ai"
	"github.com/kibanyadev/dojo/internal/catalog"
	"github.com/kibanyadev/dojo/internal/exam/limits"
)

const (
	maxUTF8Rune        = 4
	promptWrapperBytes = 1800
	wantSumTokens      = 14851
)

// R80: the largest legal exam review input fits the input cap, so an over-cap answer cannot exist.
func TestExamReviewInputFitsTheCap(t *testing.T) {
	rubric := catalog.MaxExamCriteria * (catalog.MaxCriterionIDBytes + catalog.MaxExamCriterion*maxUTF8Rune)
	bytes := limits.MaxAnswerBytes + catalog.MaxBriefBytes + rubric + promptWrapperBytes
	if got := (bytes + 2) / 3; got > wantSumTokens || got >= limits.ExamReviewInputTokens {
		t.Errorf("largest input = %d estimated tokens, want <= %d and under %d", got, wantSumTokens, limits.ExamReviewInputTokens)
	}
	if limits.ExamReviewInputTokens != 15000 || limits.ExamReviewOutputTokens != 5500 {
		t.Errorf("caps = %d / %d", limits.ExamReviewInputTokens, limits.ExamReviewOutputTokens)
	}
}

// Every reply the validator accepts fits the output cap, so a valid reply is never cut.
func TestExamReviewOutputFitsTheCap(t *testing.T) {
	got := (ai.MaxReplyBytes + 2) / 3
	if got > limits.ExamReviewOutputTokens {
		t.Errorf("largest reply = %d estimated tokens, over the cap %d", got, limits.ExamReviewOutputTokens)
	}
}

// The wrapper allowance covers the real system prompt and message frame, with a rubric line's
// punctuation for every criterion and the longest delimiter.
func TestPromptWrapperAllowanceIsReal(t *testing.T) {
	frame := len(ai.SystemPrompt) + len(ai.UserMessage(ai.Request{Delimiter: strings.Repeat("d", 29)})) + 5*catalog.MaxExamCriteria
	if frame > promptWrapperBytes {
		t.Errorf("system prompt and wrapper = %d bytes, allowance %d", frame, promptWrapperBytes)
	}
}
