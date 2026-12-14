package main

import (
	"errors"
	"fmt"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/kibanyadev/dojo/cmd/dojo-check/internal/accounts"
	"github.com/kibanyadev/dojo/internal/exam/checks"
)

// Caps of R75, one budget per run.
const (
	maxFileBytes  = 1 << 20
	maxReadBytes  = 16 << 20
	maxDirEntries = 4096
	maxRunEntries = 10000
)

// Syscall seams, replaced by tests.
var (
	openat2 = unix.Openat2
	sysRead = unix.Read
)

// disk reads the evidence tree only through in-root resolution from one O_PATH descriptor.
type disk struct {
	root    int
	read    int
	entries int
	users   cached[map[string]accounts.User]
	grps    cached[map[string]accounts.Group]
	shadow  cached[map[string]bool]
}

// node is a path's leaf, stat'ed without following it, and its resolved parent.
type node struct {
	parent int
	name   string
	st     unix.Stat_t
}

func (n *node) close() { _ = unix.Close(n.parent) }

func (n *node) kind() string {
	switch n.st.Mode & unix.S_IFMT {
	case unix.S_IFREG:
		return "file"
	case unix.S_IFDIR:
		return "dir"
	case unix.S_IFLNK:
		return "symlink"
	}
	return "other"
}

func openDisk(root string) (*disk, error) {
	fd, err := unix.Open(root, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open evidence: %w", err)
	}
	probe := unix.OpenHow{Flags: unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC, Resolve: unix.RESOLVE_IN_ROOT}
	pfd, err := openat2(fd, ".", &probe)
	if err != nil {
		closeFD(fd)
		return nil, fmt.Errorf("openat2 unavailable: %w", err)
	}
	closeFD(pfd)
	return &disk{root: fd}, nil
}

func (d *disk) close() { closeFD(d.root) }

func closeFD(fd int) { _ = unix.Close(fd) }

// reason maps a resolution error to its closed code: ELOOP is a loop or a refused magic link, and
// only EXDEV is an escape.
func reason(err error) string {
	switch {
	case errors.Is(err, unix.ENOENT), errors.Is(err, unix.ENOTDIR):
		return checks.ReasonMissing
	case errors.Is(err, unix.ELOOP):
		return checks.ReasonLoop
	case errors.Is(err, unix.EXDEV):
		return checks.ReasonEscape
	}
	return checks.ReasonUnreadable
}

// lstat resolves p's parent inside the root, clamping .. and absolute symlinks to it, and stats the leaf
// without following it. p is a validated checkable path.
func (d *disk) lstat(p string) (*node, string) {
	dir, name := ".", strings.TrimPrefix(p, "/")
	if i := strings.LastIndexByte(name, '/'); i >= 0 {
		dir, name = name[:i], name[i+1:]
	}
	how := unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_IN_ROOT | unix.RESOLVE_NO_MAGICLINKS,
	}
	fd, err := openat2(d.root, dir, &how)
	for try := 0; errors.Is(err, unix.EAGAIN) && try < 3; try++ {
		fd, err = openat2(d.root, dir, &how)
	}
	if err != nil {
		return nil, reason(err)
	}
	n := &node{parent: fd, name: name}
	if err := unix.Fstatat(fd, name, &n.st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		n.close()
		return nil, reason(err)
	}
	return n, ""
}

// open opens the leaf without following it and refuses it unless it is still the inode lstat saw.
func (d *disk) open(n *node, flags int) (int, string) {
	fd, err := unix.Openat(n.parent, n.name, flags|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, checks.ReasonUnreadable
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil || st.Dev != n.st.Dev || st.Ino != n.st.Ino || st.Mode != n.st.Mode {
		_ = unix.Close(fd)
		return -1, checks.ReasonUnreadable
	}
	return fd, ""
}

// readFile reads a regular file of at most 1 MiB within the run's 16 MiB, allocating for its size and
// growing only if it grew since the stat.
func (d *disk) readFile(n *node) ([]byte, string) {
	if n.kind() != "file" {
		return nil, checks.ReasonNotRegular
	}
	if n.st.Size > maxFileBytes {
		return nil, checks.ReasonTooLarge
	}
	fd, r := d.open(n, unix.O_RDONLY)
	if r != "" {
		return nil, r
	}
	defer closeFD(fd)
	room := min(maxFileBytes, maxReadBytes-d.read)
	buf := make([]byte, min(int(n.st.Size), room)+1)
	got := 0
	for got <= room {
		if got == len(buf) {
			buf = append(buf, make([]byte, min(len(buf), room+1-len(buf)))...)
		}
		k, err := sysRead(fd, buf[got:])
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			d.read += min(got, room)
			return nil, checks.ReasonUnreadable
		}
		if k == 0 {
			break
		}
		got += k
	}
	d.read += min(got, room)
	switch {
	case got > maxFileBytes:
		return nil, checks.ReasonTooLarge
	case got > room:
		return nil, checks.ReasonLimit
	}
	return buf[:got], ""
}

// readDir lists at most 4,096 names within the run's 10,000.
func (d *disk) readDir(n *node) ([]string, string) {
	if n.kind() != "dir" {
		return nil, checks.ReasonWrongType
	}
	fd, r := d.open(n, unix.O_RDONLY|unix.O_DIRECTORY)
	if r != "" {
		return nil, r
	}
	defer closeFD(fd)
	return d.list(fd)
}

// list reads the names of an open directory under the same caps.
func (d *disk) list(fd int) ([]string, string) {
	room := max(0, min(maxDirEntries, maxRunEntries-d.entries))
	var names []string
	buf := make([]byte, 8192)
	for len(names) <= room {
		k, err := unix.Getdents(fd, buf)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return nil, checks.ReasonUnreadable
		}
		if k == 0 {
			break
		}
		_, _, names = unix.ParseDirent(buf[:k], room+1-len(names), names)
	}
	d.entries += len(names)
	switch {
	case len(names) > maxDirEntries:
		return nil, checks.ReasonTooManyEntries
	case len(names) > room:
		return nil, checks.ReasonLimit
	}
	return names, ""
}

func (d *disk) readlink(n *node) (string, string) {
	if n.kind() != "symlink" {
		return "", checks.ReasonWrongType
	}
	buf := make([]byte, unix.PathMax)
	k, err := unix.Readlinkat(n.parent, n.name, buf)
	if err != nil || k >= len(buf) {
		return "", checks.ReasonUnreadable
	}
	return string(buf[:k]), ""
}
