package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/kibanyadev/dojo/internal/exam/checks"
	"github.com/kibanyadev/dojo/internal/runner/backend"
)

// snapshotScript prints one line per node one level under @P@ (itself first, name empty): type, mode, uid, gid,
// size, digest of the content or of a symlink's target text, and the name in hex. BEGIN and END tell a cut tail.
const snapshotScript = `set -eu
P=@P@
echo BEGIN
find "$P" -maxdepth 1 -printf '%y %m %U %G %s %P\0' | while IFS= read -r -d '' rec; do
	t=${rec%% *}; rec=${rec#* }; m=${rec%% *}; rec=${rec#* }; u=${rec%% *}; rec=${rec#* }
	g=${rec%% *}; rec=${rec#* }; s=${rec%% *}; n=${rec#* }
	f=$P/$n; [ -n "$n" ] || f=$P
	h=-
	case $t in
	f) h=$(sha256sum < "$f" | cut -c1-64) ;;
	l) h=$(readlink -n -- "$f" | sha256sum | cut -c1-64) ;;
	esac
	echo "$t $m $u $g $s $h x$(printf %s "$n" | od -An -v -tx1 | tr -d ' \n')"
done
echo END
`

func shq(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// snapshot reads the watch paths of a post-setup machine into a baseline. The content is ours and trusted (R90).
func (h *harness) snapshot(ctx context.Context, inst backend.Instance, watch []string) (checks.Baseline, error) {
	base := checks.Baseline{}
	for _, p := range watch {
		res, err := h.be.Exec(ctx, inst, backend.ExecRequest{Script: []byte(strings.Replace(snapshotScript, "@P@", shq(p), 1)), Timeout: scriptTimeout})
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", p, err)
		}
		if res.ExitCode != 0 {
			return nil, fmt.Errorf("read %s: exit %d: %s", p, res.ExitCode, res.Output)
		}
		self, entries, err := parseSnapshot(string(res.Output))
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", p, err)
		}
		if self.Type == "dir" {
			self.Entries = entries
		}
		if err := h.fillLines(ctx, inst, p, &self); err != nil {
			return nil, err
		}
		for name, e := range self.Entries {
			if err := h.fillLines(ctx, inst, p+"/"+name, &e); err != nil {
				return nil, err
			}
			self.Entries[name] = e
		}
		base[p] = self
	}
	return base, nil
}

func parseSnapshot(out string) (self checks.Entry, entries map[string]checks.Entry, err error) {
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) < 3 || lines[0] != "BEGIN" || lines[len(lines)-1] != "END" {
		return self, nil, errors.New("the listing is cut or garbled (a watched directory may be too large)")
	}
	types := map[string]string{"f": "file", "d": "dir", "l": "symlink"}
	found := false
	for _, l := range lines[1 : len(lines)-1] {
		f := strings.Fields(l)
		if len(f) != 7 || f[6][0] != 'x' || types[f[0]] == "" {
			return self, nil, fmt.Errorf("unexpected listing line %q", l)
		}
		name, err := hex.DecodeString(f[6][1:])
		if err != nil {
			return self, nil, err
		}
		mode, err1 := strconv.ParseUint(f[1], 8, 16)
		uid, err2 := strconv.Atoi(f[2])
		gid, err3 := strconv.Atoi(f[3])
		size, err4 := strconv.ParseInt(f[4], 10, 64)
		if err := errors.Join(err1, err2, err3, err4); err != nil {
			return self, nil, fmt.Errorf("listing line %q: %w", l, err)
		}
		e := checks.Entry{Type: types[f[0]], Mode: fmt.Sprintf("%04o", mode), UID: uid, GID: gid, Size: size}
		if f[0] == "d" {
			e.Size = 0 // a directory's own size is never compared
		}
		if f[5] != "-" {
			e.SHA256 = f[5]
		}
		if len(name) == 0 {
			self, found = e, true
			continue
		}
		if entries == nil {
			entries = map[string]checks.Entry{}
		}
		entries[string(name)] = e
	}
	if !found {
		return self, nil, errors.New("the listing has no entry for the path itself")
	}
	return self, entries, nil
}

// fillLines sets Lines for a text file of at most 64 KiB, split raw on \n with no empty element after a final newline.
func (h *harness) fillLines(ctx context.Context, inst backend.Instance, path string, e *checks.Entry) error {
	if e.Type != "file" || e.Size == 0 || e.Size > maxLineBytes {
		return nil
	}
	var body []byte
	for off := int64(0); off < e.Size; off += chunkBytes {
		res, err := h.be.Exec(ctx, inst, backend.ExecRequest{Script: []byte(fmt.Sprintf("set -eu; tail -c +%d -- %s | head -c %d | base64 -w0", off+1, shq(path), chunkBytes)), Timeout: scriptTimeout})
		if err != nil {
			return fmt.Errorf("read %s: %w", path, err)
		}
		if res.ExitCode != 0 {
			return fmt.Errorf("read %s: exit %d: %s", path, res.ExitCode, res.Output)
		}
		part, err := base64.StdEncoding.DecodeString(string(res.Output))
		if err != nil {
			return fmt.Errorf("read %s: %w", path, err)
		}
		body = append(body, part...)
	}
	if int64(len(body)) != e.Size || !utf8.Valid(body) || bytes.IndexByte(body, 0) >= 0 {
		return nil
	}
	e.Lines = strings.Split(strings.TrimSuffix(string(body), "\n"), "\n")
	return nil
}
