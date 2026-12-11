// Package checks is the declarative format of an exam variant's checks/ directory (section 3.14,
// R76): types, strict decoding and validation. It reads no disk and imports no database, Docker or
// network package.
package checks

import (
	"bytes"
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// File names inside a variant's checks/ directory.
const (
	FileName     = "checks.yaml"
	BaselineName = "baseline.json"

	MaxWatch  = 16
	MaxChecks = 64
	MaxAny    = 4
	MinAny    = 2
)

const (
	maxPath    = 255
	maxLabel   = 120
	maxRegexp  = 200
	maxIDChars = 32
)

// Roots are the checkable roots (R70): the seven paths kept on named volumes.
var Roots = []string{"/etc", "/var", "/srv", "/home", "/root", "/opt", "/usr/local"}

// dockerOwned are the files Docker bind-mounts over the volume; a check on them would differ by backend.
var dockerOwned = map[string]bool{"/etc/hosts": true, "/etc/hostname": true, "/etc/resolv.conf": true}

var (
	idRE    = regexp.MustCompile(`^[a-z0-9-]{1,32}$`)
	modeRE  = regexp.MustCompile(`^[0-7]{4}$`)
	sha256R = regexp.MustCompile(`^[0-9a-f]{64}$`)
	ownerRE = regexp.MustCompile(`^([a-z_][a-z0-9_.-]{0,31}|[0-9]{1,10})$`)
	nameRE  = regexp.MustCompile(`^[a-z_][a-z0-9_.-]{0,31}$`)
	unitRE  = regexp.MustCompile(`^[A-Za-z0-9:_.@-]{1,200}\.[a-z]{2,16}$`)
)

// File is checks/checks.yaml.
type File struct {
	Watch  []string `yaml:"watch"`
	Checks []Check  `yaml:"checks"`
}

// Check is one assertion of a machine item, or an any of alternatives.
type Check struct {
	ID        string `yaml:"id"`
	Item      string `yaml:"item"`
	Label     string `yaml:"label"`
	Assertion `yaml:",inline"`
	Any       []Assertion `yaml:"any"`
}

// Assertion is a path with one assertion, or a user, group or unit block (which take no path).
type Assertion struct {
	Path   string `yaml:"path"`
	Is     *Is    `yaml:"is"`
	Absent *bool  `yaml:"absent"`
	Text   *Text  `yaml:"text"`
	Dir    *Dir   `yaml:"dir"`
	User   *User  `yaml:"user"`
	Group  *Group `yaml:"group"`
	Unit   *Unit  `yaml:"unit"`
}

// Is asserts the leaf's type, owner, mode, size, hash or symlink target; the leaf is never followed.
type Is struct {
	Type      string `yaml:"type"`
	Owner     string `yaml:"owner"`
	Group     string `yaml:"group"`
	Mode      string `yaml:"mode"`
	ModeClear string `yaml:"mode_clear"`
	MinSize   *int64 `yaml:"min_size"`
	MaxSize   *int64 `yaml:"max_size"`
	SHA256    string `yaml:"sha256"`
	Target    string `yaml:"target"`
}

// Text asserts on the lines of a regular file.
type Text struct {
	HasLine    string `yaml:"has_line"`
	LacksLine  string `yaml:"lacks_line"`
	Matches    string `yaml:"matches"`
	LacksMatch string `yaml:"lacks_match"`
}

// Dir asserts on the entry names of a directory.
type Dir struct {
	Has   []string `yaml:"has"`
	Lacks []string `yaml:"lacks"`
	Only  []string `yaml:"only"`
}

// User asserts on a passwd entry; Exists defaults to true.
type User struct {
	Name   string   `yaml:"name"`
	Exists *bool    `yaml:"exists"`
	Shell  string   `yaml:"shell"`
	Home   string   `yaml:"home"`
	Groups []string `yaml:"groups"`
	Locked *bool    `yaml:"locked"`
}

// Group asserts on a group entry; Exists defaults to true.
type Group struct {
	Name    string   `yaml:"name"`
	Exists  *bool    `yaml:"exists"`
	Members []string `yaml:"members"`
}

// Unit asserts on how an admin configured a systemd unit.
type Unit struct {
	Name    string `yaml:"name"`
	Enabled *bool  `yaml:"enabled"`
	Masked  *bool  `yaml:"masked"`
}

// Parse decodes checks.yaml strictly and validates it against the exam's machine item codes. file
// names the file in errors.
func Parse(file string, raw []byte, machineItems []string) (*File, error) {
	var f File
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&f); err != nil {
		return nil, decodeError(file, raw, err)
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); err == nil {
		return nil, fmt.Errorf("%s: more than one YAML document", file)
	}
	is := &issues{file: file}
	f.validate(is, machineItems)
	if err := is.err(); err != nil {
		return nil, err
	}
	return &f, nil
}

var lineRE = regexp.MustCompile(`line (\d+)`)

// decodeError names the file and, when the line falls inside a check, its id.
func decodeError(file string, raw []byte, err error) error {
	var te *yaml.TypeError
	if !errors.As(err, &te) {
		return fmt.Errorf("%s: %s", file, strings.TrimPrefix(err.Error(), "yaml: "))
	}
	var doc yaml.Node
	_ = yaml.Unmarshal(raw, &doc)
	var errs []error
	for _, m := range te.Errors {
		where := file
		if sub := lineRE.FindStringSubmatch(m); sub != nil {
			var n int
			_, _ = fmt.Sscanf(sub[1], "%d", &n)
			if id := checkAt(&doc, n); id != "" {
				where = fmt.Sprintf("%s: check %q", file, id)
			}
		}
		errs = append(errs, fmt.Errorf("%s: %s", where, m))
	}
	return errors.Join(errs...)
}

// checkAt returns the id of the check whose item spans the line, or "".
func checkAt(doc *yaml.Node, line int) string {
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return ""
	}
	m := doc.Content[0]
	for i := 0; i+1 < len(m.Content); i += 2 {
		seq := m.Content[i+1]
		if m.Content[i].Value != "checks" || seq.Kind != yaml.SequenceNode {
			continue
		}
		for j, item := range seq.Content {
			end := 1 << 30
			if j+1 < len(seq.Content) {
				end = seq.Content[j+1].Line
			}
			if line < item.Line || line >= end {
				continue
			}
			for k := 0; k+1 < len(item.Content); k += 2 {
				if item.Content[k].Value == "id" {
					return item.Content[k+1].Value
				}
			}
		}
	}
	return ""
}

type issues struct {
	file string
	errs []error
}

func (is *issues) add(check, field, format string, args ...any) {
	where := is.file
	if check != "" {
		where += fmt.Sprintf(": check %q", check)
	}
	if field != "" {
		where += ": " + field
	}
	is.errs = append(is.errs, fmt.Errorf("%s: %s", where, fmt.Sprintf(format, args...)))
}

func (is *issues) err() error { return errors.Join(is.errs...) }

// CheckablePath reports why p is not a path a check or a watch may name (R70).
func CheckablePath(p string) error {
	switch {
	case len(p) > maxPath:
		return fmt.Errorf("longer than %d bytes", maxPath)
	case !utf8.ValidString(p) || strings.ContainsFunc(p, func(r rune) bool { return r < 0x20 || r == 0x7f }):
		return errors.New("has a NUL or control character")
	case !strings.HasPrefix(p, "/"):
		return errors.New("must be absolute")
	case p != path.Clean(p):
		return errors.New("must be clean (no ., .., // or trailing /)")
	case dockerOwned[p]:
		return errors.New("is a file Docker owns, so it reads differently per backend")
	}
	for _, r := range Roots {
		if p == r || strings.HasPrefix(p, r+"/") {
			return nil
		}
	}
	return fmt.Errorf("must be under one of %s", strings.Join(Roots, ", "))
}
