package main

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/kibanyadev/dojo/internal/exam/checks"
)

// check returns a closed reason, or "" for an assertion run refuses beforehand (an internal error).
// An any passes when one alternative passes and otherwise reports the first one's reason.
func (d *disk) check(c *checks.Check) string {
	if c.Any == nil {
		return d.assert(&c.Assertion)
	}
	first := ""
	for i := range c.Any {
		r := d.assert(&c.Any[i])
		if r == checks.ReasonOK {
			return r
		}
		if i == 0 {
			first = r
		}
	}
	return first
}

func (d *disk) assert(a *checks.Assertion) string {
	switch {
	case a.User != nil:
		return d.user(a.User)
	case a.Group != nil:
		return d.group(a.Group)
	case a.Unit != nil:
		return d.unit(a.Unit)
	}
	n, r := d.lstat(a.Path)
	if a.Absent != nil {
		switch r {
		case "":
			n.close()
			return checks.ReasonWrongType
		case checks.ReasonMissing:
			return checks.ReasonOK
		}
		return r
	}
	if r != "" {
		return r
	}
	defer n.close()
	switch {
	case a.Is != nil:
		return d.is(n, a.Is)
	case a.Text != nil:
		return d.text(n, a.Text)
	case a.Dir != nil:
		return d.dir(n, a.Dir)
	}
	return ""
}

func (d *disk) is(n *node, v *checks.Is) string {
	perm := uint64(n.st.Mode & 0o7777)
	if v.Type != "" && n.kind() != v.Type {
		return checks.ReasonWrongType
	}
	owner, r := matchID(v.Owner, n.st.Uid, d.uidOf)
	if r != "" {
		return r
	}
	group, r := matchID(v.Group, n.st.Gid, d.gidOf)
	if r != "" {
		return r
	}
	switch {
	case !owner:
		return checks.ReasonWrongOwner
	case !group:
		return checks.ReasonWrongGroup
	case v.Mode != "" && perm != octal(v.Mode):
		return checks.ReasonWrongMode
	case v.ModeClear != "" && perm&octal(v.ModeClear) != 0:
		return checks.ReasonWrongMode
	case v.MinSize != nil && n.st.Size < *v.MinSize, v.MaxSize != nil && n.st.Size > *v.MaxSize:
		return checks.ReasonWrongSize
	}
	if v.Target != "" {
		t, r := d.readlink(n)
		if r != "" {
			return r
		}
		if t != v.Target {
			return checks.ReasonWrongTarget
		}
	}
	if v.SHA256 != "" {
		b, r := d.readFile(n)
		if r != "" {
			return r
		}
		if sum := sha256.Sum256(b); hex.EncodeToString(sum[:]) != v.SHA256 {
			return checks.ReasonWrongContent
		}
	}
	return checks.ReasonOK
}

func sameID(want string, got uint32) bool {
	id, err := strconv.ParseUint(want, 10, 32)
	return err == nil && uint32(id) == got
}

func octal(s string) uint64 {
	m, _ := strconv.ParseUint(s, 8, 16)
	return m
}

// text splits on \n with no element after a final newline and trims trailing whitespace per line.
func (d *disk) text(n *node, v *checks.Text) string {
	b, r := d.readFile(n)
	if r != "" {
		return r
	}
	lines := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	if len(b) == 0 {
		lines = nil
	}
	for i, l := range lines {
		lines[i] = strings.TrimRightFunc(l, unicode.IsSpace)
	}
	matches := func(expr string) (bool, bool) {
		re, err := regexp.Compile(expr)
		if err != nil {
			return false, false
		}
		return slices.ContainsFunc(lines, re.MatchString), true
	}
	ok := (v.HasLine == "" || slices.Contains(lines, v.HasLine)) &&
		(v.LacksLine == "" || !slices.Contains(lines, v.LacksLine))
	for _, m := range []struct {
		expr string
		want bool
	}{{v.Matches, true}, {v.LacksMatch, false}} {
		if m.expr == "" {
			continue
		}
		hit, valid := matches(m.expr)
		if !valid {
			return ""
		}
		ok = ok && hit == m.want
	}
	if !ok {
		return checks.ReasonWrongContent
	}
	return checks.ReasonOK
}

func (d *disk) dir(n *node, v *checks.Dir) string {
	names, r := d.readDir(n)
	if r != "" {
		return r
	}
	ok := true
	for _, h := range v.Has {
		ok = ok && slices.Contains(names, h)
	}
	for _, l := range v.Lacks {
		ok = ok && !slices.Contains(names, l)
	}
	if v.Only != nil {
		only := map[string]bool{}
		for _, o := range v.Only {
			only[o] = true
		}
		ok = ok && len(only) == len(names)
		for _, name := range names {
			ok = ok && only[name]
		}
	}
	if !ok {
		return checks.ReasonWrongContent
	}
	return checks.ReasonOK
}
