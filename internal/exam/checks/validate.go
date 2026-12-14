package checks

import (
	"fmt"
	"regexp"
	"strings"
)

// validate checks f against the exam's machine items; a request (machineItems nil, request true)
// carries no labels, is checked for item codes only, and may hold no checks when it has watch paths (R81).
func (f *File) validate(is *issues, machineItems []string, request bool) {
	if n := len(f.Watch); n > MaxWatch {
		is.add("", "watch", "needs at most %d paths, got %d", MaxWatch, n)
	}
	seenWatch := map[string]bool{}
	for i, p := range f.Watch {
		field := fmt.Sprintf("watch[%d]", i)
		if err := CheckablePath(p); err != nil {
			is.add("", field, "%q %v", p, err)
		}
		if seenWatch[p] {
			is.add("", field, "%q appears twice", p)
		}
		seenWatch[p] = true
		for _, q := range f.Watch {
			if strings.HasPrefix(p, q+"/") {
				is.add("", field, "%q is inside watch path %q (watch paths must not nest)", p, q)
			}
		}
	}
	switch n := len(f.Checks); {
	case n == 0 && request && len(f.Watch) > 0:
	case n < 1 || n > MaxChecks:
		is.add("", "checks", "needs 1 to %d checks, got %d", MaxChecks, n)
	}
	machine := map[string]bool{}
	for _, c := range machineItems {
		machine[c] = true
	}
	covered := map[string]bool{}
	ids := map[string]bool{}
	for i := range f.Checks {
		c := &f.Checks[i]
		id := c.ID
		if !idRE.MatchString(id) {
			is.add("", fmt.Sprintf("checks[%d].id", i), "%q must match [a-z0-9-]{1,%d}", id, maxIDChars)
			id = fmt.Sprintf("#%d", i)
		} else if ids[id] {
			is.add(id, "id", "appears twice")
		}
		ids[id] = true
		switch {
		case request && !itemRE.MatchString(c.Item):
			is.add(id, "item", "%q is not an item code", c.Item)
		case !request && !machine[c.Item]:
			is.add(id, "item", "%q is not a machine item of exam.yaml", c.Item)
		}
		covered[c.Item] = true
		if request {
			c.validate(is, id)
			continue
		}
		if l := strings.TrimSpace(c.Label); l == "" || c.Label != l || len([]rune(c.Label)) > maxLabel || hasControl(c.Label) {
			is.add(id, "label", "needs 1 to %d characters on one line", maxLabel)
		}
		c.validate(is, id)
	}
	for _, code := range machineItems {
		if !covered[code] {
			is.add("", "checks", "machine item %q has no check", code)
		}
	}
}

func (c *Check) validate(is *issues, id string) {
	n := c.count()
	if c.Any != nil {
		n++
	}
	if n != 1 {
		is.add(id, "", "needs exactly one of is, absent, text, dir, user, group, unit or any, got %d", n)
		return
	}
	if c.Any == nil {
		c.Assertion.validate(is, id, "")
		return
	}
	if c.Path != "" {
		is.add(id, "path", "belongs inside each alternative of any")
	}
	if k := len(c.Any); k < MinAny || k > MaxAny {
		is.add(id, "any", "needs %d to %d alternatives, got %d", MinAny, MaxAny, k)
	}
	for i := range c.Any {
		if c.Any[i].count() != 1 {
			is.add(id, fmt.Sprintf("any[%d]", i), "needs exactly one assertion")
			continue
		}
		c.Any[i].validate(is, id, fmt.Sprintf("any[%d].", i))
	}
}

func (a *Assertion) count() int {
	n := 0
	for _, set := range []bool{a.Is != nil, a.Absent != nil, a.Text != nil, a.Dir != nil, a.User != nil, a.Group != nil, a.Unit != nil} {
		if set {
			n++
		}
	}
	return n
}

func (a *Assertion) validate(is *issues, id, pre string) {
	onPath := a.Is != nil || a.Absent != nil || a.Text != nil || a.Dir != nil
	switch {
	case onPath && a.Path == "":
		is.add(id, pre+"path", "is required")
	case onPath:
		if err := CheckablePath(a.Path); err != nil {
			is.add(id, pre+"path", "%q %v", a.Path, err)
		}
	case a.Path != "":
		is.add(id, pre+"path", "is not used by user, group or unit")
	}
	switch {
	case a.Is != nil:
		a.Is.validate(is, id, pre+"is.")
	case a.Absent != nil && !*a.Absent:
		is.add(id, pre+"absent", "must be true")
	case a.Text != nil:
		a.Text.validate(is, id, pre+"text.")
	case a.Dir != nil:
		a.Dir.validate(is, id, pre+"dir.")
	case a.User != nil:
		a.User.validate(is, id, pre+"user.")
	case a.Group != nil:
		a.Group.validate(is, id, pre+"group.")
	case a.Unit != nil:
		a.Unit.validate(is, id, pre+"unit.")
	}
}

func (v *Is) validate(is *issues, id, f string) {
	set := 0
	for _, s := range []string{v.Type, v.Owner, v.Group, v.Mode, v.ModeClear, v.SHA256, v.Target} {
		if s != "" {
			set++
		}
	}
	if v.MinSize != nil {
		set++
	}
	if v.MaxSize != nil {
		set++
	}
	if set == 0 {
		is.add(id, strings.TrimSuffix(f, "."), "needs at least one field")
	}
	if v.Type != "" && v.Type != "file" && v.Type != "dir" && v.Type != "symlink" {
		is.add(id, f+"type", "%q must be file, dir or symlink", v.Type)
	}
	for field, s := range map[string]string{"owner": v.Owner, "group": v.Group} {
		if s != "" && !ownerRE.MatchString(s) {
			is.add(id, f+field, "%q must be a name or a decimal id", s)
		}
	}
	for field, s := range map[string]string{"mode": v.Mode, "mode_clear": v.ModeClear} {
		if s != "" && !modeRE.MatchString(s) {
			is.add(id, f+field, "%q must be exactly four octal digits (quote it)", s)
		}
	}
	if v.SHA256 != "" && !sha256R.MatchString(v.SHA256) {
		is.add(id, f+"sha256", "must be 64 lowercase hex digits")
	}
	if v.Target != "" && hasControl(v.Target) {
		is.add(id, f+"target", "has a NUL or control character")
	}
	for field, n := range map[string]*int64{"min_size": v.MinSize, "max_size": v.MaxSize} {
		if n != nil && *n < 0 {
			is.add(id, f+field, "must not be negative")
		}
	}
	if v.MinSize != nil && v.MaxSize != nil && *v.MinSize > *v.MaxSize {
		is.add(id, f+"min_size", "is above max_size")
	}
}

func (v *Text) validate(is *issues, id, f string) {
	if *v == (Text{}) {
		is.add(id, strings.TrimSuffix(f, "."), "needs at least one field")
	}
	for field, s := range map[string]string{"has_line": v.HasLine, "lacks_line": v.LacksLine} {
		if strings.ContainsAny(s, "\n\r") || s != strings.TrimRight(s, " \t") {
			is.add(id, f+field, "must be one line with no trailing whitespace (the file's lines are trimmed)")
		}
	}
	for field, s := range map[string]string{"matches": v.Matches, "lacks_match": v.LacksMatch} {
		if len(s) > maxRegexp {
			is.add(id, f+field, "is longer than %d characters", maxRegexp)
		} else if _, err := regexp.Compile(s); err != nil {
			is.add(id, f+field, "is not valid RE2")
		}
	}
}

func (v *Dir) validate(is *issues, id, f string) {
	if len(v.Has)+len(v.Lacks) == 0 && v.Only == nil {
		is.add(id, strings.TrimSuffix(f, "."), "needs at least one field")
	}
	for field, names := range map[string][]string{"has": v.Has, "lacks": v.Lacks, "only": v.Only} {
		for _, n := range names {
			if !entryName(n) {
				is.add(id, f+field, "%q is not an entry name", n)
			}
		}
	}
}

func (v *User) validate(is *issues, id, f string) {
	if !nameRE.MatchString(v.Name) {
		is.add(id, f+"name", "%q is not a user name", v.Name)
	}
	for field, p := range map[string]string{"shell": v.Shell, "home": v.Home} {
		if p != "" && (!strings.HasPrefix(p, "/") || len(p) > maxPath || hasControl(p)) {
			is.add(id, f+field, "%q must be an absolute path", p)
		}
	}
	checkNames(is, id, f+"groups", v.Groups)
	if v.Exists != nil && !*v.Exists && (v.Shell != "" || v.Home != "" || v.Groups != nil || v.Locked != nil) {
		is.add(id, f+"exists", "false takes no other field")
	}
}

func (v *Group) validate(is *issues, id, f string) {
	if !nameRE.MatchString(v.Name) {
		is.add(id, f+"name", "%q is not a group name", v.Name)
	}
	checkNames(is, id, f+"members", v.Members)
	if v.Exists != nil && !*v.Exists && v.Members != nil {
		is.add(id, f+"exists", "false takes no other field")
	}
}

func (v *Unit) validate(is *issues, id, f string) {
	if !unitRE.MatchString(v.Name) {
		is.add(id, f+"name", "%q is not a unit file name", v.Name)
	}
	if v.Enabled == nil && v.Masked == nil {
		is.add(id, strings.TrimSuffix(f, "."), "needs enabled or masked")
	}
}

func checkNames(is *issues, id, field string, names []string) {
	for _, n := range names {
		if !nameRE.MatchString(n) {
			is.add(id, field, "%q is not a name", n)
		}
	}
}

func hasControl(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7f })
}

func entryName(n string) bool { return entryShape(n) && !hasControl(n) }

func entryShape(n string) bool {
	return n != "" && n != "." && n != ".." && len(n) <= 255 && !strings.Contains(n, "/")
}
