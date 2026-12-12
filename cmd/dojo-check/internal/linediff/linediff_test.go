package linediff

import (
	"bytes"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestSplit(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{"", nil},
		{"\n", []string{""}},
		{"a", []string{"a"}},
		{"a\n", []string{"a"}},
		{"a\n\n", []string{"a", ""}},
		{"a\r\nb  \n", []string{"a\r", "b  "}},
		{"a\x00b\nc", []string{"a\x00b", "c"}},
	}
	for _, c := range cases {
		if got := Split([]byte(c.in)); !slices.Equal(got, c.want) {
			t.Errorf("Split(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestSpan(t *testing.T) {
	cases := []struct {
		name        string
		old, cur    string
		from, to    int
		wantChanged bool
	}{
		{"same", "a b c", "a b c", 0, 0, false},
		{"one line", "a b c", "a B c", 2, 2, true},
		{"first", "a b c", "A b c", 1, 1, true},
		{"last", "a b c", "a b C", 3, 3, true},
		{"two apart", "a b c d e", "a B c D e", 2, 4, true},
		{"appended", "a b", "a b c d", 3, 4, true},
		{"prepended", "a b", "x a b", 1, 1, true},
		{"removed middle", "a b c", "a c", 2, 2, true},
		{"removed last", "a b c", "a b", 2, 2, true},
		{"removed first", "a b c", "b c", 1, 1, true},
		{"emptied", "a b", "", 0, 0, true},
		{"from empty", "", "a b", 1, 2, true},
		{"repeated lines", "x x x", "x x x x", 4, 4, true},
		{"replaced all", "a b", "c d e", 1, 3, true},
		{"prefix and suffix never share a line", "a b a", "a b a b a", 4, 5, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			from, to, changed := Span(strings.Fields(c.old), strings.Fields(c.cur))
			if from != c.from || to != c.to || changed != c.wantChanged {
				t.Fatalf("Span = %d, %d, %v; want %d, %d, %v", from, to, changed, c.from, c.to, c.wantChanged)
			}
		})
	}
}

// The worst case is linear: two files of 1,048,576 identical lines that differ only in the middle line
// cost one pass from each end.
func TestSpanWorstCaseIsLinear(t *testing.T) {
	const n = 1 << 20
	old := Split(bytes.Repeat([]byte("\n"), n))
	cur := slices.Clone(old)
	cur[n/2] = "x"
	start := time.Now()
	from, to, changed := Span(old, cur)
	took := time.Since(start)
	if !changed || from != n/2+1 || to != n/2+1 {
		t.Fatalf("Span = %d, %d, %v", from, to, changed)
	}
	t.Logf("1,048,576 lines: %v", took)
	if took > time.Second {
		t.Fatalf("Span took %v", took)
	}
}

// Span's answer always names a span of the new file outside which both files agree, aligned from each end.
func FuzzSpan(f *testing.F) {
	f.Add([]byte("a\nb\nc\n"), []byte("a\nB\nc\n"))
	f.Add([]byte("x\nx\n"), []byte("x\nx\nx\n"))
	f.Add([]byte(""), []byte("\n"))
	f.Add([]byte("a\x00\n\n"), []byte("\n\n\n"))
	f.Fuzz(func(t *testing.T, a, b []byte) {
		old, cur := Split(a), Split(b)
		from, to, changed := Span(old, cur)
		if changed == slices.Equal(old, cur) {
			t.Fatalf("changed %v for %q and %q", changed, old, cur)
		}
		if !changed {
			if from != 0 || to != 0 {
				t.Fatalf("lines %d, %d without a change", from, to)
			}
			return
		}
		if len(cur) == 0 {
			if from != 0 || to != 0 {
				t.Fatalf("lines %d, %d in an empty file", from, to)
			}
			return
		}
		if from < 1 || to < from || to > len(cur) {
			t.Fatalf("lines %d, %d out of 1..%d", from, to, len(cur))
		}
		head, tail := from-1, len(cur)-to
		if head+tail > len(old) {
			t.Fatalf("lines %d, %d count an old line twice", from, to)
		}
		if head > len(old) || !slices.Equal(cur[:head], old[:head]) {
			t.Fatalf("lines before %d differ", from)
		}
		if tail > len(old) || !slices.Equal(cur[to:], old[len(old)-tail:]) {
			t.Fatalf("lines after %d differ", to)
		}
	})
}
