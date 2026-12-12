package main

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"

	"golang.org/x/sys/unix"

	"github.com/kibanyadev/dojo/cmd/dojo-check/internal/linediff"
	"github.com/kibanyadev/dojo/internal/exam/checks"
)

// changes collects the diff: at most four per watch path, and each (path, kind) once across all of them, so
// unprintable entry names, all shown as "(a file)", give one change per kind.
type changes struct {
	list []checks.Change
	n    int
	seen map[[2]string]bool
}

func (c *changes) full() bool { return c.n >= checks.MaxChangesPerPath }

func (c *changes) add(path, kind string, from, to int) {
	k := [2]string{path, kind}
	if c.full() || c.seen[k] {
		return
	}
	c.seen[k] = true
	c.n++
	c.list = append(c.list, checks.Change{Path: path, Kind: kind, From: from, To: to})
}

// diff compares each watch path with its baseline (R81), in watch order. What cannot be observed is
// reported as a change, never as silence: a path that cannot be resolved is removed, and a listing or
// content that cannot be read is changed with no lines.
func (d *disk) diff(watch []string, base checks.Baseline) []checks.Change {
	c := &changes{list: []checks.Change{}, seen: map[[2]string]bool{}}
	for _, p := range watch {
		c.n = 0
		d.diffWatch(c, p, base[p])
	}
	return c.list
}

func (d *disk) diffWatch(c *changes, p string, b checks.Entry) {
	n, r := d.lstat(p)
	if r != "" {
		c.add(p, checks.ChangeRemoved, 0, 0)
		return
	}
	defer n.close()
	d.diffNode(c, p, n, b)
	if n.kind() == "dir" && b.Type == "dir" {
		d.diffEntries(c, p, n, b.Entries)
	}
}

// diffNode reports a different type alone; otherwise content, mode, then owner (uid or gid).
func (d *disk) diffNode(c *changes, p string, n *node, b checks.Entry) {
	if n.kind() != b.Type {
		c.add(p, checks.ChangeType, 0, 0)
		return
	}
	if from, to, ok := d.content(n, b); ok {
		c.add(p, checks.ChangeChanged, from, to)
	}
	if uint64(n.st.Mode&0o7777) != octal(b.Mode) {
		c.add(p, checks.ChangeMode, 0, 0)
	}
	if int64(n.st.Uid) != int64(b.UID) || int64(n.st.Gid) != int64(b.GID) {
		c.add(p, checks.ChangeOwner, 0, 0)
	}
}

// diffEntries lists the directory once, within the entry caps, and compares each name one level down,
// in byte order: the baseline's and the disk's names merged. A listing that fails is the directory changed.
func (d *disk) diffEntries(c *changes, dir string, n *node, base map[string]checks.Entry) {
	fd, r := d.open(n, unix.O_RDONLY|unix.O_DIRECTORY)
	if r != "" {
		c.add(dir, checks.ChangeChanged, 0, 0)
		return
	}
	defer closeFD(fd)
	names, r := d.list(fd)
	if r != "" {
		c.add(dir, checks.ChangeChanged, 0, 0)
		return
	}
	now := make(map[string]bool, len(names))
	for _, name := range names {
		now[name] = true
	}
	for name := range base {
		if !now[name] {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	for _, name := range names {
		if c.full() {
			return
		}
		p := checks.EntryPath(dir, name)
		b, was := base[name]
		switch {
		case !was:
			c.add(p, checks.ChangeAdded, 0, 0)
		case !now[name]:
			c.add(p, checks.ChangeRemoved, 0, 0)
		default:
			e := &node{parent: fd, name: name}
			if err := unix.Fstatat(fd, name, &e.st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
				if reason(err) == checks.ReasonMissing {
					c.add(p, checks.ChangeRemoved, 0, 0)
				} else {
					c.add(p, checks.ChangeChanged, 0, 0)
				}
				continue
			}
			if p != dir+"/"+name {
				// "(a file)" has no baseline lines the parser can check.
				b.Lines = nil
			}
			d.diffNode(c, p, e, b)
		}
	}
}

// content reports a different size, digest, symlink target or line, and content it cannot read. Lines are
// compared only when the baseline holds them and the file is still at most 64 KiB; else the change has no
// lines (0, 0).
func (d *disk) content(n *node, b checks.Entry) (from, to int, changed bool) {
	sized := n.st.Size != b.Size
	switch n.kind() {
	case "symlink":
		t, r := d.readlink(n)
		if r != "" {
			return 0, 0, true
		}
		return 0, 0, sized || b.SHA256 != "" && digest([]byte(t)) != b.SHA256
	case "file":
	default:
		return 0, 0, false
	}
	if len(b.Lines) == 0 {
		if sized || b.SHA256 == "" {
			return 0, 0, sized
		}
		body, r := d.readFile(n)
		return 0, 0, r != "" || digest(body) != b.SHA256
	}
	if n.st.Size > linediff.MaxBytes {
		return 0, 0, true
	}
	body, r := d.readFile(n)
	if r != "" {
		return 0, 0, true
	}
	cur := linediff.Split(body)
	if from, to, ok := linediff.Span(b.Lines, cur); ok {
		return from, to, true
	}
	if sized || b.SHA256 != "" && digest(body) != b.SHA256 {
		return len(cur), len(cur), true
	}
	return 0, 0, false
}

func digest(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}
