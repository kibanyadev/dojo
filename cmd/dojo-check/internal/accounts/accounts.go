// Package accounts parses a guest's /etc/passwd, /etc/group and /etc/shadow as hostile input (section 3.14,
// R75). The files are the whole account database: nsswitch, userdb and other NSS sources are not read.
package accounts

import (
	"errors"
	"strconv"
	"strings"
)

// Bounds on one file, beside the checker's 1 MiB per-file read cap.
const (
	MaxLines     = 10000
	MaxLineBytes = 4096
)

// ErrMalformed refuses a whole file. It never carries a field, so no shadow hash can reach an error.
var ErrMalformed = errors.New("accounts: malformed file")

// User is a passwd entry.
type User struct {
	UID, GID    uint32
	Home, Shell string
}

// Group is a group entry; Members is its supplementary member list.
type Group struct {
	GID     uint32
	Members []string
}

// ParsePasswd reads name:password:uid:gid:gecos:home:shell lines. Empty lines and lines starting with #
// are skipped, any other malformed line refuses the file, and the first entry of a name wins (getpwnam).
func ParsePasswd(b []byte) (map[string]User, error) {
	out := map[string]User{}
	err := each(b, 7, func(f []string) error {
		uid, ok1 := id(f[2])
		gid, ok2 := id(f[3])
		if !ok1 || !ok2 {
			return ErrMalformed
		}
		if _, dup := out[f[0]]; !dup {
			out[f[0]] = User{UID: uid, GID: gid, Home: f[5], Shell: f[6]}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ParseGroup reads name:password:gid:members lines with ParsePasswd's rules; empty members are dropped.
func ParseGroup(b []byte) (map[string]Group, error) {
	out := map[string]Group{}
	err := each(b, 4, func(f []string) error {
		gid, ok := id(f[2])
		if !ok {
			return ErrMalformed
		}
		if _, dup := out[f[0]]; dup {
			return nil
		}
		var members []string
		for _, m := range strings.Split(f[3], ",") {
			if m != "" {
				members = append(members, m)
			}
		}
		out[f[0]] = Group{GID: gid, Members: members}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ParseShadow reads nine-field shadow lines with ParsePasswd's rules and keeps only whether each password
// field starts with ! or *. No other field is kept.
func ParseShadow(b []byte) (map[string]bool, error) {
	out := map[string]bool{}
	err := each(b, 9, func(f []string) error {
		if _, dup := out[f[0]]; !dup {
			out[f[0]] = strings.HasPrefix(f[1], "!") || strings.HasPrefix(f[1], "*")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func each(b []byte, fields int, fn func([]string) error) error {
	s := strings.TrimSuffix(string(b), "\n")
	if s == "" {
		return nil
	}
	if strings.Count(s, "\n") >= MaxLines || strings.IndexByte(s, 0) >= 0 {
		return ErrMalformed
	}
	for line := range strings.SplitSeq(s, "\n") {
		if len(line) > MaxLineBytes {
			return ErrMalformed
		}
		if line == "" || line[0] == '#' {
			continue
		}
		f := strings.Split(line, ":")
		if len(f) != fields || !validName(f[0]) {
			return ErrMalformed
		}
		if err := fn(f); err != nil {
			return err
		}
	}
	return nil
}

// validName refuses an empty name and any space or control byte, so " bob" never stands for bob.
func validName(n string) bool {
	return n != "" && !strings.ContainsFunc(n, func(r rune) bool { return r <= ' ' || r == 0x7f })
}

// id is a decimal id below 4294967295, which is (uid_t)-1.
func id(s string) (uint32, bool) {
	n, err := strconv.ParseUint(s, 10, 32)
	if err != nil || n == 1<<32-1 {
		return 0, false
	}
	return uint32(n), true
}
