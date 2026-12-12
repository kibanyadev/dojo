package checks

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Reasons a check result may carry (R75: closed codes, never file content).
const (
	ReasonOK             = "ok"
	ReasonMissing        = "missing"
	ReasonWrongType      = "wrong_type"
	ReasonWrongOwner     = "wrong_owner"
	ReasonWrongGroup     = "wrong_group"
	ReasonWrongMode      = "wrong_mode"
	ReasonWrongSize      = "wrong_size"
	ReasonWrongContent   = "wrong_content"
	ReasonWrongTarget    = "wrong_target"
	ReasonNotRegular     = "not_regular"
	ReasonTooLarge       = "too_large"
	ReasonTooManyEntries = "too_many_entries"
	ReasonEscape         = "escape"
	ReasonLoop           = "loop"
	ReasonUnreadable     = "unreadable"
	ReasonLimit          = "limit"
)

// Kinds of change the diff reports for a watch path.
const (
	ChangeChanged = "changed"
	ChangeAdded   = "added"
	ChangeRemoved = "removed"
	ChangeMode    = "mode"
	ChangeOwner   = "owner"
	ChangeType    = "type"
)

// MaxLines bounds a change's line numbers: the checker reads at most 1 MiB of a file, so no file
// has more lines.
const MaxLines = 1 << 20

// MaxChangesPerPath bounds the changes reported for one watch path.
const MaxChangesPerPath = 4

const (
	maxEntryName = 120
	// UnnamedEntry stands for an entry name that is not printable UTF-8 of at most 120 bytes.
	UnnamedEntry = "(a file)"
)

var reasons = map[string]bool{
	ReasonOK: true, ReasonMissing: true, ReasonWrongType: true, ReasonWrongOwner: true, ReasonWrongGroup: true,
	ReasonWrongMode: true, ReasonWrongSize: true, ReasonWrongContent: true, ReasonWrongTarget: true,
	ReasonNotRegular: true, ReasonTooLarge: true, ReasonTooManyEntries: true, ReasonEscape: true,
	ReasonLoop: true, ReasonUnreadable: true, ReasonLimit: true,
}

var kinds = map[string]bool{
	ChangeChanged: true, ChangeAdded: true, ChangeRemoved: true, ChangeMode: true, ChangeOwner: true, ChangeType: true,
}

// Answer is what dojo-check prints: one result per check and the changes of the watch paths.
type Answer struct {
	Version    int      `json:"version"`
	Results    []Result `json:"results"`
	Changes    []Change `json:"changes"`
	DurationMS int64    `json:"duration_ms"`
}

// Result is one check's outcome.
type Result struct {
	ID     string `json:"id"`
	Passed bool   `json:"passed"`
	Reason string `json:"reason"`
}

// Change is one difference from the baseline. From and To are the first and last changed line of the
// new file, 1-based, for a changed file whose lines are known; zero otherwise.
type Change struct {
	Path string `json:"path"`
	Kind string `json:"kind"`
	From int    `json:"from,omitempty"`
	To   int    `json:"to,omitempty"`
}

// EntryPath names an entry one level under a watched directory, replacing a name that is not
// printable UTF-8 of at most 120 bytes.
func EntryPath(dir, name string) string {
	if !printableName(name) {
		name = UnnamedEntry
	}
	return dir + "/" + name
}

func printableName(n string) bool {
	if n == "" || len(n) > maxEntryName || !utf8.ValidString(n) || strings.Contains(n, "/") {
		return false
	}
	for _, r := range n {
		if r == utf8.RuneError || !unicode.IsPrint(r) {
			return false
		}
	}
	return true
}

// ParseAnswer decodes dojo-check's output strictly and checks it against the request it answers:
// exactly the request's ids, closed reasons and kinds, changes on watch paths in order. Entry names
// are sanitized in the returned answer. Nothing in the output is trusted beyond that.
func ParseAnswer(raw []byte, req *Request) (*Answer, error) {
	var a Answer
	if err := decodeStrict("answer", raw, MaxAnswerBytes, &a); err != nil {
		return nil, err
	}
	is := &issues{file: "answer"}
	if a.Version != Version {
		is.add("", "version", "must be %d, got %d", Version, a.Version)
	}
	if a.DurationMS < 0 {
		is.add("", "duration_ms", "must not be negative")
	}
	a.checkResults(is, req)
	a.checkChanges(is, req)
	if err := is.err(); err != nil {
		return nil, err
	}
	return &a, nil
}

func (a *Answer) checkResults(is *issues, req *Request) {
	want := map[string]bool{}
	for _, c := range req.Checks {
		want[c.ID] = true
	}
	seen := map[string]bool{}
	for i, r := range a.Results {
		field := fmt.Sprintf("results[%d]", i)
		if !want[r.ID] || seen[r.ID] {
			is.add("", field, "ids must be exactly the request's")
		}
		seen[r.ID] = true
		if !reasons[r.Reason] {
			is.add("", field, "unknown reason")
		} else if r.Passed != (r.Reason == ReasonOK) {
			is.add("", field, "passed must hold exactly when the reason is ok")
		}
	}
	if len(seen) != len(want) {
		is.add("", "results", "ids must be exactly the request's")
	}
}

func (a *Answer) checkChanges(is *issues, req *Request) {
	index := map[string]int{}
	for i, p := range req.Watch {
		index[p] = i
	}
	type key struct{ path, kind string }
	seenChange := map[key]bool{}
	last, count := -1, 0
	for i := range a.Changes {
		c := &a.Changes[i]
		field := fmt.Sprintf("changes[%d]", i)
		w, ok := index[c.Path]
		base := req.Baseline[c.Path]
		if !ok {
			dir, name, cut := cutLast(c.Path)
			if w, ok = index[dir]; !cut || !ok || !entryShape(name) {
				is.add("", field, "path is not a watch path or an entry one level under one")
				continue
			}
			if req.Baseline[dir].Type != "dir" {
				is.add("", field, "the baseline does not hold %s as a directory", dir)
				continue
			}
			entry, inBaseline := req.Baseline[dir].Entries[name]
			if printableName(name) && name != UnnamedEntry {
				if c.Kind == ChangeAdded && inBaseline {
					is.add("", field, "an added entry is already in the baseline")
				}
				if c.Kind != ChangeAdded && !inBaseline {
					is.add("", field, "the entry is not in the baseline")
				}
			}
			c.Path = EntryPath(dir, name)
			base = entry
		}
		if w < last {
			is.add("", field, "changes must follow the watch order")
		}
		if w != last {
			last, count = w, 0
		}
		if count++; count > MaxChangesPerPath {
			is.add("", field, "at most %d changes per watch path", MaxChangesPerPath)
		}
		if !kinds[c.Kind] {
			is.add("", field, "unknown kind")
		}
		k := key{c.Path, c.Kind}
		if seenChange[k] {
			is.add("", field, "the same kind of change on the same path twice")
		}
		seenChange[k] = true
		wantLines := c.Kind == ChangeChanged && len(base.Lines) > 0
		switch {
		case wantLines && (c.From != 0 || c.To != 0) && (c.From < 1 || c.To < c.From || c.To > MaxLines):
			is.add("", field, "lines must satisfy 1 <= from <= to <= %d", MaxLines)
		case !wantLines && (c.From != 0 || c.To != 0):
			is.add("", field, "lines belong to a changed file the baseline holds lines of")
		}
	}
}

func cutLast(p string) (dir, name string, ok bool) {
	i := strings.LastIndexByte(p, '/')
	if i <= 0 {
		return "", "", false
	}
	return p[:i], p[i+1:], true
}
