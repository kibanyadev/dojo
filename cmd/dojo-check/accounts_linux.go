package main

import (
	"slices"
	"strings"

	"github.com/kibanyadev/dojo/cmd/dojo-check/internal/accounts"
	"github.com/kibanyadev/dojo/internal/exam/checks"
)

const unitDir = "/etc/systemd/system"

// cached is an account file read and parsed at most once per run; r is its failure reason.
type cached[T any] struct {
	done bool
	v    T
	r    string
}

// load reads an account file through the in-root reader: a symlink is not_regular, never followed, and a
// file the parser refuses is unreadable. The read buffer is cleared once parsed.
func load[T any](d *disk, c *cached[T], path string, parse func([]byte) (T, error)) (T, string) {
	if !c.done {
		c.done = true
		c.v, c.r = read(d, path, parse)
	}
	return c.v, c.r
}

func read[T any](d *disk, path string, parse func([]byte) (T, error)) (T, string) {
	var zero T
	n, r := d.lstat(path)
	if r != "" {
		return zero, r
	}
	defer n.close()
	b, r := d.readFile(n)
	if r != "" {
		return zero, r
	}
	defer clear(b)
	v, err := parse(b)
	if err != nil {
		return zero, checks.ReasonUnreadable
	}
	return v, ""
}

func (d *disk) passwd() (map[string]accounts.User, string) {
	return load(d, &d.users, "/etc/passwd", accounts.ParsePasswd)
}

func (d *disk) groups() (map[string]accounts.Group, string) {
	return load(d, &d.grps, "/etc/group", accounts.ParseGroup)
}

// matchID compares a decimal id directly and a name through the guest's file; an unknown name never matches.
func matchID(want string, got uint32, byName func(string) (uint32, bool, string)) (bool, string) {
	if want == "" {
		return true, ""
	}
	if want[0] >= '0' && want[0] <= '9' {
		return sameID(want, got), ""
	}
	id, ok, r := byName(want)
	return ok && id == got, r
}

func (d *disk) uidOf(name string) (uint32, bool, string) {
	pw, r := d.passwd()
	u, ok := pw[name]
	return u.UID, ok, r
}

func (d *disk) gidOf(name string) (uint32, bool, string) {
	gr, r := d.groups()
	g, ok := gr[name]
	return g.GID, ok, r
}

// user reads shadow only for locked, and keeps nothing of it but whether each password field is locked.
func (d *disk) user(v *checks.User) string {
	pw, r := d.passwd()
	if r != "" {
		return r
	}
	u, ok := pw[v.Name]
	switch {
	case v.Exists != nil && !*v.Exists:
		return gone(ok)
	case !ok:
		return checks.ReasonMissing
	case v.Shell != "" && u.Shell != v.Shell, v.Home != "" && u.Home != v.Home:
		return checks.ReasonWrongContent
	}
	if len(v.Groups) > 0 {
		gr, r := d.groups()
		if r != "" {
			return r
		}
		for _, name := range v.Groups {
			if !slices.Contains(gr[name].Members, v.Name) {
				return checks.ReasonWrongGroup
			}
		}
	}
	if v.Locked != nil {
		sh, r := load(d, &d.shadow, "/etc/shadow", accounts.ParseShadow)
		if r != "" {
			return r
		}
		if locked, ok := sh[v.Name]; !ok || locked != *v.Locked {
			return checks.ReasonWrongContent
		}
	}
	return checks.ReasonOK
}

func (d *disk) group(v *checks.Group) string {
	gr, r := d.groups()
	if r != "" {
		return r
	}
	g, ok := gr[v.Name]
	switch {
	case v.Exists != nil && !*v.Exists:
		return gone(ok)
	case !ok:
		return checks.ReasonMissing
	}
	for _, m := range v.Members {
		if !slices.Contains(g.Members, m) {
			return checks.ReasonWrongContent
		}
	}
	return checks.ReasonOK
}

func gone(exists bool) string {
	if exists {
		return checks.ReasonWrongContent
	}
	return checks.ReasonOK
}

// unit reads only /etc/systemd/system, which must be a real directory or absent; a *.wants or *.requires
// entry counts only when it is a real directory and the unit's name in it a symlink, whose target is not read.
func (d *disk) unit(v *checks.Unit) string {
	dir, r := d.lstat(unitDir)
	switch {
	case r == checks.ReasonMissing:
		dir = nil
	case r != "":
		return r
	default:
		defer dir.close()
		if dir.kind() != "dir" {
			return checks.ReasonWrongType
		}
	}
	if v.Masked != nil {
		masked, r := d.masked(dir, v.Name)
		if r != "" {
			return r
		}
		if masked != *v.Masked {
			return checks.ReasonWrongContent
		}
	}
	if v.Enabled != nil {
		enabled, r := d.enabled(dir, v.Name)
		if r != "" {
			return r
		}
		if enabled != *v.Enabled {
			return checks.ReasonWrongContent
		}
	}
	return checks.ReasonOK
}

func (d *disk) masked(dir *node, name string) (bool, string) {
	if dir == nil {
		return false, ""
	}
	n, r := d.lstat(unitDir + "/" + name)
	if r == checks.ReasonMissing {
		return false, ""
	}
	if r != "" {
		return false, r
	}
	defer n.close()
	if n.kind() != "symlink" {
		return false, ""
	}
	t, r := d.readlink(n)
	return t == "/dev/null", r
}

func (d *disk) enabled(dir *node, name string) (bool, string) {
	if dir == nil {
		return false, ""
	}
	entries, r := d.readDir(dir)
	if r != "" {
		return false, r
	}
	for _, e := range entries {
		if !strings.HasSuffix(e, ".wants") && !strings.HasSuffix(e, ".requires") {
			continue
		}
		isDir, r := d.isKind(unitDir+"/"+e, "dir")
		if r != "" {
			return false, r
		}
		if !isDir {
			continue
		}
		ok, r := d.isKind(unitDir+"/"+e+"/"+name, "symlink")
		if r != "" || ok {
			return ok, r
		}
	}
	return false, ""
}

// isKind lstats p without following its leaf; a missing path is not of any kind.
func (d *disk) isKind(p, kind string) (bool, string) {
	n, r := d.lstat(p)
	if r == checks.ReasonMissing {
		return false, ""
	}
	if r != "" {
		return false, r
	}
	defer n.close()
	return n.kind() == kind, ""
}
