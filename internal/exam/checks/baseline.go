package checks

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"sort"
)

// MaxBaselineBytes bounds checks/baseline.json.
const MaxBaselineBytes = 192 << 10

// Baseline is checks/baseline.json: the post-setup state of each watch path.
type Baseline map[string]Entry

// Entry is a path's state; a directory also lists its entries, one level down. Lines is set only
// for a text file of at most 64 KiB, else only the hash.
type Entry struct {
	Type    string           `json:"type"`
	Mode    string           `json:"mode"`
	UID     int              `json:"uid"`
	GID     int              `json:"gid"`
	Size    int64            `json:"size"`
	SHA256  string           `json:"sha256,omitempty"`
	Lines   []string         `json:"lines,omitempty"`
	Entries map[string]Entry `json:"entries,omitempty"`
}

// ParseBaseline decodes baseline.json strictly and checks it holds exactly the watch paths.
func ParseBaseline(file string, raw []byte, watch []string) (Baseline, error) {
	if len(raw) > MaxBaselineBytes {
		return nil, fmt.Errorf("%s: larger than %d bytes", file, MaxBaselineBytes)
	}
	var b Baseline
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&b); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("%s: more than one JSON value", file)
	}
	is := &issues{file: file}
	b.validate(is, watch)
	if err := is.err(); err != nil {
		return nil, err
	}
	return b, nil
}

func (b Baseline) validate(is *issues, watch []string) {
	want := map[string]bool{}
	for _, p := range watch {
		want[p] = true
		if _, ok := b[p]; !ok {
			is.add("", p, "is a watch path with no baseline")
		}
	}
	paths := make([]string, 0, len(b))
	for p := range b {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		if !want[p] {
			is.add("", p, "is not a watch path")
			continue
		}
		b[p].validate(is, p, true)
	}
}

func (e Entry) validate(is *issues, field string, top bool) {
	if e.Type != "file" && e.Type != "dir" && e.Type != "symlink" {
		is.add("", field, "type %q must be file, dir or symlink", e.Type)
	}
	if !modeRE.MatchString(e.Mode) {
		is.add("", field, "mode %q must be four octal digits", e.Mode)
	}
	if e.UID < 0 || e.GID < 0 || e.Size < 0 {
		is.add("", field, "uid, gid and size must not be negative")
	}
	if e.SHA256 != "" && !sha256R.MatchString(e.SHA256) {
		is.add("", field, "sha256 must be 64 lowercase hex digits")
	}
	if len(e.Lines) > 0 && e.Type != "file" {
		is.add("", field, "lines belong to a file")
	}
	if len(e.Entries) > 0 && (e.Type != "dir" || !top) {
		is.add("", field, "entries belong to a watched directory, one level only")
	}
	for name, c := range e.Entries {
		if !entryName(name) {
			is.add("", field, "%q is not an entry name", name)
			continue
		}
		c.validate(is, field+"/"+name, false)
	}
}
