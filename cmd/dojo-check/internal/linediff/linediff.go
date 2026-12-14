// Package linediff finds the span of a text file's lines that changed against its baseline (R81).
package linediff

import "strings"

// MaxBytes is the largest file whose lines are compared; past it the lines are unknown (R81).
const MaxBytes = 64 << 10

// Split splits b on \n with no element after a final newline, as baseline.json's lines.
func Split(b []byte) []string {
	if len(b) == 0 {
		return nil
	}
	return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
}

// Span returns the first and last changed line of cur, 1-based, by trimming the lines both files share
// at the start and at the end: one pass from each end, O(bytes of both) time, no allocation. A span
// that only removed lines names the line after the removal, or the last line; an emptied file is 0, 0.
func Span(old, cur []string) (from, to int, changed bool) {
	n := min(len(old), len(cur))
	head := 0
	for head < n && old[head] == cur[head] {
		head++
	}
	if head == len(old) && head == len(cur) {
		return 0, 0, false
	}
	tail := 0
	for tail < n-head && old[len(old)-1-tail] == cur[len(cur)-1-tail] {
		tail++
	}
	from, to = head+1, len(cur)-tail
	if from > to {
		from = min(from, len(cur))
		to = from
	}
	return from, to, true
}
