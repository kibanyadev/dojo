// Package flags is the typed registry of system_flags keys the operator service may change (design
// 3.12, R39): a type and bounds per key, strict parsing, and the soft cap <= hard cap rule. A key
// outside the registry is not editable.
package flags

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// MaxHours bounds the hour flags: the longest calendar month.
const MaxHours = 744

// Kind is a flag's value type.
type Kind int

// The flag kinds.
const (
	KindBool Kind = iota
	KindInt
)

// Def describes one editable flag. Min and Max apply to integers only.
type Def struct {
	Key      string
	Kind     Kind
	Min, Max int
	Effect   string
}

var (
	// ErrNotEditable is returned for a key outside the registry.
	ErrNotEditable = errors.New("not editable here")
	// ErrInvalid is returned for input that is not a value of the key's type.
	ErrInvalid = errors.New("invalid value")
	// ErrOutOfRange is returned for an integer outside the key's bounds.
	ErrOutOfRange = errors.New("out of range")
	// ErrCapOrder is returned when the soft cap would exceed the hard cap.
	ErrCapOrder = errors.New("cap order")
)

const (
	softKey = "supporter_soft_cap_h"
	hardKey = "supporter_hard_cap_h"
)

// PassReviewRequired reads the stored value of pass_review_required (design 3.13, R47): anything but a JSON
// false reads true, so a missing, malformed or mistyped value never publishes a pass by itself. raw is nil
// for a missing row.
func PassReviewRequired(raw []byte) bool { return string(bytes.TrimSpace(raw)) != "false" }

// SpendAlarmKey is the flag of the exam spend alarm (design 3.14, R87).
const SpendAlarmKey = "exam_spend_alarm_h"

// SpendOver reports whether seconds of exam machine time reach alarmH hours; an alarm of 0 is off.
func SpendOver(seconds int64, alarmH int) bool {
	return alarmH > 0 && seconds >= int64(alarmH)*3600
}

// registry order is the display order on A3.
var registry = []Def{
	{"hosted_labs_open", KindBool, 0, 0, "Learners can start hosted labs. Reaches every API task within 30 seconds; running labs are not stopped when it closes."},
	{"max_concurrent_machines", KindInt, 0, 500, "Every running machine, warm ones included. Lowering it stops nothing: new starts wait in line."},
	{"max_free_lab_machines", KindInt, 0, 500, "Lab machines learners hold. Lowering it stops nothing: new starts wait in line."},
	{"warm_pool_size", KindInt, 0, 50, "Spare machines kept running so a start is fast. Each costs money while it waits."},
	{"free_hosted_h", KindInt, 0, 100, "Free hosted hours a month. Applies to the next start; a running session keeps its stop time."},
	{softKey, KindInt, 1, MaxHours, "Supporter hours after which we ask for an hour pack."},
	{hardKey, KindInt, 1, MaxHours, "Supporter hours after which hosted machines stop for the month."},
	{"max_exam_machines", KindInt, 0, 100, "Exam slots, kept free for exams only. Raising it takes slots from hosted labs."},
	{"exam_warm_pool_size", KindInt, 0, 20, "Spare exam machines kept running so an exam starts fast. Each costs money while it waits."},
	{"pass_review_required", KindBool, 0, 0, "A pass waits for an operator before it is published. Keep it on until the prompt-injection eval set passes (section 2.7)."},
	{"ai_reviews_enabled", KindBool, 0, 0, "Writing-task and feedback reviews. Reaches every API task within 30 seconds."},
	{SpendAlarmKey, KindInt, 0, 100000, "Exam machine hours this month above which A1 and A3 show an alarm. 0 turns it off. It never stops an exam."},
}

// All returns the registry in display order.
func All() []Def { return append([]Def(nil), registry...) }

// Lookup returns the definition of key.
func Lookup(key string) (Def, bool) {
	for _, d := range registry {
		if d.Key == key {
			return d, true
		}
	}
	return Def{}, false
}

// Value is a parsed flag value; Bool or Int is set according to Kind.
type Value struct {
	Kind Kind
	Bool bool
	Int  int
}

// JSON returns the canonical JSON stored in system_flags.value.
func (v Value) JSON() []byte {
	if v.Kind == KindBool {
		return []byte(strconv.FormatBool(v.Bool))
	}
	return []byte(strconv.Itoa(v.Int))
}

// Same reports whether raw, as read from the database, is exactly this value's canonical JSON.
func (v Value) Same(raw []byte) bool { return bytes.Equal(bytes.TrimSpace(raw), v.JSON()) }

// rangeError carries the bounds for the message the form shows.
type rangeError struct{ min, max int }

func (e rangeError) Error() string {
	return fmt.Sprintf("That value is out of range (%d to %d).", e.min, e.max)
}
func (rangeError) Is(target error) bool { return target == ErrOutOfRange }

type capError struct {
	soft  bool
	other int
}

func (e capError) Error() string {
	if e.soft {
		return fmt.Sprintf("The soft cap cannot be above the hard cap (%d).", e.other)
	}
	return fmt.Sprintf("The hard cap cannot be below the soft cap (%d).", e.other)
}
func (capError) Is(target error) bool { return target == ErrCapOrder }

// Parse reads a form value for key: "true" or "false" for a boolean, a plain decimal integer
// within the bounds for an integer.
func Parse(key, input string) (Value, error) {
	d, ok := Lookup(key)
	if !ok {
		return Value{}, ErrNotEditable
	}
	s := strings.TrimSpace(input)
	if d.Kind == KindBool {
		switch s {
		case "true":
			return Value{Kind: KindBool, Bool: true}, nil
		case "false":
			return Value{Kind: KindBool}, nil
		}
		return Value{}, ErrInvalid
	}
	n, err := strconv.Atoi(s)
	if err != nil || !canonicalInt(s) {
		return Value{}, ErrInvalid
	}
	if n < d.Min || n > d.Max {
		return Value{}, rangeError{d.Min, d.Max}
	}
	return Value{Kind: KindInt, Int: n}, nil
}

// Decode reads a stored JSON value for key. It reports false for an unknown key, a wrong type, a
// non-integral number or a value outside the bounds, so the caller can show the row as malformed.
func Decode(key string, raw []byte) (Value, bool) {
	d, ok := Lookup(key)
	if !ok {
		return Value{}, false
	}
	s := string(bytes.TrimSpace(raw))
	switch d.Kind {
	case KindBool:
		if !json.Valid(raw) || (s != "true" && s != "false") {
			return Value{}, false
		}
		return Value{Kind: KindBool, Bool: s == "true"}, true
	default:
		n, err := strconv.Atoi(s)
		if err != nil || !canonicalInt(s) || n < d.Min || n > d.Max {
			return Value{}, false
		}
		return Value{Kind: KindInt, Int: n}, true
	}
}

// CheckCaps enforces soft <= hard when key is one of the two cap flags and val is its new value.
// soft and hard are the stored values; the one being changed is ignored.
func CheckCaps(key string, val, soft, hard int) error {
	switch key {
	case softKey:
		if val > hard {
			return capError{soft: true, other: hard}
		}
	case hardKey:
		if val < soft {
			return capError{other: soft}
		}
	}
	return nil
}

const (
	examKey     = "max_exam_machines"
	examPoolKey = "exam_warm_pool_size"
	ceilingKey  = "max_concurrent_machines"
)

// LinkedKeys returns the keys whose stored values CheckLimits reads for key, including key itself. Writers
// lock them sorted by key, so every writer takes them in the same order. It is nil for a key with no cross-flag rule.
func LinkedKeys(key string) []string {
	switch key {
	case softKey, hardKey:
		return []string{hardKey, softKey}
	case examKey, examPoolKey, ceilingKey:
		return []string{ceilingKey, examPoolKey, examKey}
	}
	return nil
}

type limitError struct{ msg string }

func (e limitError) Error() string      { return e.msg }
func (limitError) Is(target error) bool { return target == ErrCapOrder }

// CheckLimits enforces the cross-flag rules of the exam slots (design 3.13): exam_warm_pool_size <=
// max_exam_machines <= max_concurrent_machines, in both directions, so lowering the ceiling below the slots
// is refused as well. stored returns another flag's stored value, false when it is missing or malformed
// (such a partner imposes no limit). A key outside these three passes.
func CheckLimits(key string, val int, stored func(key string) (int, bool)) error {
	switch key {
	case examKey:
		if c, ok := stored(ceilingKey); ok && val > c {
			return limitError{fmt.Sprintf("The exam slots cannot be above the machine ceiling (%d).", c)}
		}
		if p, ok := stored(examPoolKey); ok && val < p {
			return limitError{fmt.Sprintf("The exam slots cannot be below the exam warm pool (%d).", p)}
		}
	case examPoolKey:
		if m, ok := stored(examKey); ok && val > m {
			return limitError{fmt.Sprintf("The exam warm pool cannot be above the exam slots (%d).", m)}
		}
	case ceilingKey:
		if m, ok := stored(examKey); ok && val < m {
			return limitError{fmt.Sprintf("The machine ceiling cannot be below the exam slots (%d).", m)}
		}
	}
	return nil
}

// canonicalInt rejects a leading plus sign, leading zeros and negative zero, which JSON forbids.
func canonicalInt(s string) bool { return strconv.Itoa(mustAtoi(s)) == s }

func mustAtoi(s string) int { n, _ := strconv.Atoi(s); return n }
