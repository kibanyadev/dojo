package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/kibanyadev/dojo/cmd/dojo-check/internal/linediff"
	"github.com/kibanyadev/dojo/internal/exam/checks"
)

// snap records p's state under root as the harness writes it to baseline.json (R90).
func snap(t *testing.T, root, p string, top bool) checks.Entry {
	t.Helper()
	full := filepath.Join(root, p)
	var st unix.Stat_t
	if err := unix.Lstat(full, &st); err != nil {
		t.Fatal(err)
	}
	e := checks.Entry{Mode: fmt.Sprintf("%04o", st.Mode&0o7777), UID: int(st.Uid), GID: int(st.Gid), Size: st.Size}
	digest := func(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFREG:
		e.Type = "file"
		b, err := os.ReadFile(full)
		if err != nil {
			t.Fatal(err)
		}
		e.SHA256 = digest(b)
		if len(b) <= linediff.MaxBytes {
			e.Lines = linediff.Split(b)
		}
	case unix.S_IFLNK:
		e.Type = "symlink"
		target, err := os.Readlink(full)
		if err != nil {
			t.Fatal(err)
		}
		e.SHA256 = digest([]byte(target))
	case unix.S_IFDIR:
		e.Type = "dir"
		if !top {
			break
		}
		ents, err := os.ReadDir(full)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range ents {
			if e.Entries == nil {
				e.Entries = map[string]checks.Entry{}
			}
			e.Entries[d.Name()] = snap(t, root, p+"/"+d.Name(), false)
		}
	}
	return e
}

func baseline(t *testing.T, root string, watch ...string) checks.Baseline {
	t.Helper()
	b := checks.Baseline{}
	for _, p := range watch {
		b[p] = snap(t, root, p, true)
	}
	return b
}

// diffOf runs a request with these watch paths through run and returns the changes ParseAnswer kept,
// with the raw answer.
func diffOf(t *testing.T, root string, watch []string, base checks.Baseline) ([]checks.Change, []byte) {
	t.Helper()
	a, raw := diffWith(t, root, []checks.Check{absentCheck("c", "/srv/none")}, watch, base)
	return a.Changes, raw
}

// diffWith runs these checks and watch paths through run and returns the answer ParseAnswer accepted.
func diffWith(t *testing.T, root string, cs []checks.Check, watch []string, base checks.Baseline) (*checks.Answer, []byte) {
	t.Helper()
	for i := range cs {
		cs[i].Item = "fixes"
	}
	raw, err := json.Marshal(checks.Request{Version: checks.Version, Checks: cs, Watch: watch, Baseline: base})
	if err != nil {
		t.Fatal(err)
	}
	req, err := checks.ParseRequest(raw)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	var out, errOut bytes.Buffer
	if code := run(bytes.NewReader(raw), &out, &errOut, root, time.Now()); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	a, err := checks.ParseAnswer(out.Bytes(), req)
	if err != nil {
		t.Fatalf("answer refused: %v\n%s", err, out.String())
	}
	for _, leak := range []string{"SECRET", "Accepting", "guest-host"} {
		if bytes.Contains(out.Bytes(), []byte(leak)) {
			t.Fatalf("the answer carries file content %q", leak)
		}
	}
	return a, out.Bytes()
}

func ch(path, kind string, lines ...int) checks.Change {
	c := checks.Change{Path: path, Kind: kind}
	if len(lines) == 2 {
		c.From, c.To = lines[0], lines[1]
	}
	return c
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestDiff(t *testing.T) {
	conf := "# app\nAccepting Yes   \nport = 8080\n\n"
	bigLine := strings.Repeat("a", 70<<10)
	for _, tc := range []struct {
		name   string
		watch  []string
		before func(t *testing.T, root string)
		mutate func(t *testing.T, root, outside string)
		root   bool
		want   []checks.Change
	}{
		{name: "unchanged", watch: []string{"/etc/app.conf", "/srv/shared", "/srv/hostlink"}},
		{name: "changed line", watch: []string{"/etc/app.conf"},
			mutate: func(t *testing.T, root, _ string) {
				write(t, filepath.Join(root, "etc/app.conf"), strings.Replace(conf, "Yes", "No", 1), 0o644)
			},
			want: []checks.Change{ch("/etc/app.conf", "changed", 2, 2)}},
		{name: "lines appended", watch: []string{"/etc/app.conf"},
			mutate: func(t *testing.T, root, _ string) {
				write(t, filepath.Join(root, "etc/app.conf"), conf+"x\ny\n", 0o644)
			},
			want: []checks.Change{ch("/etc/app.conf", "changed", 5, 6)}},
		{name: "line removed", watch: []string{"/etc/app.conf"},
			mutate: func(t *testing.T, root, _ string) {
				write(t, filepath.Join(root, "etc/app.conf"), "# app\nport = 8080\n\n", 0o644)
			},
			want: []checks.Change{ch("/etc/app.conf", "changed", 2, 2)}},
		{name: "final newline only", watch: []string{"/etc/motd"},
			mutate: func(t *testing.T, root, _ string) { write(t, filepath.Join(root, "etc/motd"), "guest-host", 0o644) },
			want:   []checks.Change{ch("/etc/motd", "changed", 1, 1)}},
		{name: "emptied", watch: []string{"/etc/motd"},
			mutate: func(t *testing.T, root, _ string) { write(t, filepath.Join(root, "etc/motd"), "", 0o644) },
			want:   []checks.Change{ch("/etc/motd", "changed")}},
		{name: "grown past 64 KiB", watch: []string{"/etc/app.conf"},
			mutate: func(t *testing.T, root, _ string) { write(t, filepath.Join(root, "etc/app.conf"), bigLine, 0o644) },
			want:   []checks.Change{ch("/etc/app.conf", "changed")}},
		{name: "huge sparse file", watch: []string{"/etc/app.conf"},
			mutate: func(t *testing.T, root, _ string) { must(t, os.Truncate(filepath.Join(root, "etc/app.conf"), 10<<30)) },
			want:   []checks.Change{ch("/etc/app.conf", "changed")}},
		{name: "hash only, same size", watch: []string{"/var/big"},
			before: func(t *testing.T, root string) { write(t, filepath.Join(root, "var/big"), bigLine, 0o644) },
			mutate: func(t *testing.T, root, _ string) {
				write(t, filepath.Join(root, "var/big"), "b"+bigLine[1:], 0o644)
			},
			want: []checks.Change{ch("/var/big", "changed")}},
		{name: "binary content", watch: []string{"/var/bin"},
			before: func(t *testing.T, root string) {
				write(t, filepath.Join(root, "var/bin"), "\x00\x01\n\x00\xff\n\x00", 0o644)
			},
			mutate: func(t *testing.T, root, _ string) {
				write(t, filepath.Join(root, "var/bin"), "\x00\x01\n\x00\xfe\n\x00", 0o644)
			},
			want: []checks.Change{ch("/var/bin", "changed", 2, 2)}},
		{name: "removed", watch: []string{"/etc/motd"},
			mutate: func(t *testing.T, root, _ string) { must(t, os.Remove(filepath.Join(root, "etc/motd"))) },
			want:   []checks.Change{ch("/etc/motd", "removed")}},
		{name: "mode", watch: []string{"/etc/motd"},
			mutate: func(t *testing.T, root, _ string) { must(t, unix.Chmod(filepath.Join(root, "etc/motd"), 0o600)) },
			want:   []checks.Change{ch("/etc/motd", "mode")}},
		{name: "owner", watch: []string{"/etc/motd"}, root: true,
			mutate: func(t *testing.T, root, _ string) { must(t, os.Lchown(filepath.Join(root, "etc/motd"), 1000, 0)) },
			want:   []checks.Change{ch("/etc/motd", "owner")}},
		{name: "group counts as owner", watch: []string{"/etc/motd"}, root: true,
			mutate: func(t *testing.T, root, _ string) { must(t, os.Lchown(filepath.Join(root, "etc/motd"), 0, 7)) },
			want:   []checks.Change{ch("/etc/motd", "owner")}},
		{name: "content then mode", watch: []string{"/etc/motd"},
			mutate: func(t *testing.T, root, _ string) {
				write(t, filepath.Join(root, "etc/motd"), "other\n", 0o644)
				must(t, unix.Chmod(filepath.Join(root, "etc/motd"), 0o666))
			},
			want: []checks.Change{ch("/etc/motd", "changed", 1, 1), ch("/etc/motd", "mode")}},
		{name: "swapped for a symlink to a secret", watch: []string{"/etc/motd"},
			mutate: func(t *testing.T, root, outside string) {
				must(t, os.Remove(filepath.Join(root, "etc/motd")))
				must(t, os.Symlink(filepath.Join(outside, "secret"), filepath.Join(root, "etc/motd")))
			},
			want: []checks.Change{ch("/etc/motd", "type")}},
		{name: "swapped for a directory", watch: []string{"/etc/motd"},
			mutate: func(t *testing.T, root, _ string) {
				must(t, os.Remove(filepath.Join(root, "etc/motd")))
				must(t, os.Mkdir(filepath.Join(root, "etc/motd"), 0o644))
			},
			want: []checks.Change{ch("/etc/motd", "type")}},
		{name: "swapped for a fifo", watch: []string{"/etc/motd"},
			mutate: func(t *testing.T, root, _ string) {
				must(t, os.Remove(filepath.Join(root, "etc/motd")))
				must(t, unix.Mkfifo(filepath.Join(root, "etc/motd"), 0o644))
			},
			want: []checks.Change{ch("/etc/motd", "type")}},
		{name: "symlink target", watch: []string{"/srv/hostlink"},
			mutate: func(t *testing.T, root, _ string) {
				must(t, os.Remove(filepath.Join(root, "srv/hostlink")))
				must(t, os.Symlink("/etc/app.conf", filepath.Join(root, "srv/hostlink")))
			},
			want: []checks.Change{ch("/srv/hostlink", "changed")}},
		{name: "symlink target of the same length", watch: []string{"/srv/hostlink"},
			mutate: func(t *testing.T, root, _ string) {
				must(t, os.Remove(filepath.Join(root, "srv/hostlink")))
				must(t, os.Symlink("/etc/mots", filepath.Join(root, "srv/hostlink")))
			},
			want: []checks.Change{ch("/srv/hostlink", "changed")}},
		{name: "parent swapped for a symlink out of the root", watch: []string{"/srv/app/conf"},
			before: func(t *testing.T, root string) { write(t, filepath.Join(root, "srv/app/conf"), "a\n", 0o644) },
			mutate: func(t *testing.T, root, outside string) {
				must(t, os.RemoveAll(filepath.Join(root, "srv/app")))
				write(t, filepath.Join(outside, "conf"), "SECRET\n", 0o644)
				must(t, os.Symlink(outside, filepath.Join(root, "srv/app")))
			},
			want: []checks.Change{ch("/srv/app/conf", "removed")}},
		{name: "parent swapped for a loop", watch: []string{"/srv/app/conf"},
			before: func(t *testing.T, root string) { write(t, filepath.Join(root, "srv/app/conf"), "a\n", 0o644) },
			mutate: func(t *testing.T, root, _ string) {
				must(t, os.RemoveAll(filepath.Join(root, "srv/app")))
				must(t, os.Symlink("app", filepath.Join(root, "srv/app")))
			},
			want: []checks.Change{ch("/srv/app/conf", "removed")}},
		{name: "unprintable entry name with lines", watch: []string{"/srv/shared"},
			before: func(t *testing.T, root string) {
				write(t, filepath.Join(root, "srv/shared", strings.Repeat("x", 200)), "1\n2\n", 0o644)
			},
			mutate: func(t *testing.T, root, _ string) {
				write(t, filepath.Join(root, "srv/shared", strings.Repeat("x", 200)), "1\nX\n", 0o644)
			},
			want: []checks.Change{ch("/srv/shared/(a file)", "changed")}},
		{name: "file over 1 MiB at the same size", watch: []string{"/var/huge"},
			before: func(t *testing.T, root string) {
				write(t, filepath.Join(root, "var/huge"), strings.Repeat("h", maxFileBytes+1), 0o644)
			},
			want: []checks.Change{ch("/var/huge", "changed")}},
		{name: "entries", watch: []string{"/srv/shared"},
			before: func(t *testing.T, root string) {
				write(t, filepath.Join(root, "srv/shared/c"), "1\n2\n3\n", 0o644)
				write(t, filepath.Join(root, "srv/shared/d"), "d", 0o644)
			},
			mutate: func(t *testing.T, root, outside string) {
				must(t, os.Remove(filepath.Join(root, "srv/shared/a")))
				write(t, filepath.Join(root, "srv/shared/c"), "1\n2\nthree\n", 0o644)
				must(t, os.Remove(filepath.Join(root, "srv/shared/d")))
				must(t, os.Symlink(filepath.Join(outside, "secret"), filepath.Join(root, "srv/shared/d")))
				write(t, filepath.Join(root, "srv/shared/aa"), "", 0o644)
			},
			want: []checks.Change{ch("/srv/shared/a", "removed"), ch("/srv/shared/aa", "added"),
				ch("/srv/shared/c", "changed", 3, 3), ch("/srv/shared/d", "type")}},
		{name: "directory mode before its entries", watch: []string{"/srv/shared"},
			mutate: func(t *testing.T, root, _ string) {
				must(t, unix.Chmod(filepath.Join(root, "srv/shared"), 0o777))
				must(t, unix.Chmod(filepath.Join(root, "srv/shared/b"), 0o600))
			},
			want: []checks.Change{ch("/srv/shared", "mode"), ch("/srv/shared/b", "mode")}},
		{name: "four per watch path, in name order", watch: []string{"/srv/shared", "/etc/motd"},
			mutate: func(t *testing.T, root, _ string) {
				for _, n := range []string{"g", "f", "e", "d", "c"} {
					write(t, filepath.Join(root, "srv/shared", n), "", 0o644)
				}
				must(t, os.Remove(filepath.Join(root, "etc/motd")))
			},
			want: []checks.Change{ch("/srv/shared/c", "added"), ch("/srv/shared/d", "added"),
				ch("/srv/shared/e", "added"), ch("/srv/shared/f", "added"), ch("/etc/motd", "removed")}},
		{name: "four per watch path inside an entry", watch: []string{"/srv/shared"},
			mutate: func(t *testing.T, root, _ string) {
				must(t, unix.Chmod(filepath.Join(root, "srv/shared"), 0o777))
				for _, n := range []string{"a", "b"} {
					write(t, filepath.Join(root, "srv/shared", n), "new\n", 0o644)
					must(t, unix.Chmod(filepath.Join(root, "srv/shared", n), 0o600))
				}
			},
			want: []checks.Change{ch("/srv/shared", "mode"), ch("/srv/shared/a", "changed", 1, 1),
				ch("/srv/shared/a", "mode"), ch("/srv/shared/b", "changed", 1, 1)}},
		{name: "unprintable names once per kind", watch: []string{"/srv/shared"},
			mutate: func(t *testing.T, root, _ string) {
				for _, n := range []string{"x\ny", "z\tw", "ok", "\xff"} {
					write(t, filepath.Join(root, "srv/shared", n), "", 0o644)
				}
			},
			want: []checks.Change{ch("/srv/shared/ok", "added"), ch("/srv/shared/(a file)", "added")}},
		{name: "entry directory swapped", watch: []string{"/srv/shared"},
			before: func(t *testing.T, root string) { must(t, os.Mkdir(filepath.Join(root, "srv/shared/sub"), 0o755)) },
			mutate: func(t *testing.T, root, _ string) {
				write(t, filepath.Join(root, "srv/shared/sub/new"), "", 0o644)
				must(t, unix.Chmod(filepath.Join(root, "srv/shared/sub"), 0o700))
			},
			want: []checks.Change{ch("/srv/shared/sub", "mode")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.root && os.Geteuid() != 0 {
				t.Skip("needs root: make test-dojo-check")
			}
			root, outside := fixture(t)
			if tc.before != nil {
				tc.before(t, root)
			}
			base := baseline(t, root, tc.watch...)
			if tc.mutate != nil {
				tc.mutate(t, root, outside)
			}
			got, _ := diffOf(t, root, tc.watch, base)
			if tc.want == nil {
				tc.want = []checks.Change{}
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("changes %+v\nwant    %+v", got, tc.want)
			}
		})
	}
}

// A directory over the entry cap reports its own changes, then changed with no lines, and none of its entries.
func TestDiffEntryCap(t *testing.T) {
	root, _ := fixture(t)
	must(t, os.MkdirAll(filepath.Join(root, "var/wide"), 0o755))
	base := baseline(t, root, "/var/wide", "/etc/motd")
	for i := range maxDirEntries + 1 {
		f, err := os.Create(filepath.Join(root, "var/wide", fmt.Sprint(i)))
		must(t, err)
		f.Close()
	}
	must(t, unix.Chmod(filepath.Join(root, "var/wide"), 0o700))
	must(t, unix.Chmod(filepath.Join(root, "etc/motd"), 0o600))
	got, _ := diffOf(t, root, []string{"/var/wide", "/etc/motd"}, base)
	want := []checks.Change{ch("/var/wide", "mode"), ch("/var/wide", "changed"), ch("/etc/motd", "mode")}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("changes %+v, want %+v", got, want)
	}
}

// A directory listed after the checks spent the run's entries is changed with no lines.
func TestDiffEntryBudget(t *testing.T) {
	root, _ := fixture(t)
	var cs []checks.Check
	for i := range 3 {
		dir := fmt.Sprintf("var/full%d", i)
		must(t, os.MkdirAll(filepath.Join(root, dir), 0o755))
		for j := range maxDirEntries {
			f, err := os.Create(filepath.Join(root, dir, fmt.Sprint(j)))
			must(t, err)
			f.Close()
		}
		cs = append(cs, dirCheck(fmt.Sprintf("full%d", i), "/"+dir, checks.Dir{Has: []string{"0"}}))
	}
	base := baseline(t, root, "/srv/shared")
	a, _ := diffWith(t, root, cs, []string{"/srv/shared"}, base)
	if a.Results[2].Reason != checks.ReasonLimit {
		t.Fatalf("the checks did not spend the budget: %+v", a.Results)
	}
	if want := []checks.Change{ch("/srv/shared", "changed")}; !reflect.DeepEqual(a.Changes, want) {
		t.Fatalf("changes %+v, want %+v", a.Changes, want)
	}
}

// A file read after the checks spent the run's 16 MiB is changed with no lines, though nothing changed.
func TestDiffReadBudget(t *testing.T) {
	root, _ := fixture(t)
	block := strings.Repeat("z", maxFileBytes)
	write(t, filepath.Join(root, "var/spend"), block, 0o644)
	sum := sha256.Sum256([]byte(block))
	spend := checks.Check{ID: "spend", Assertion: checks.Assertion{Path: "/var/spend", Is: &checks.Is{SHA256: hex.EncodeToString(sum[:])}}}
	var watch []string
	for i := range checks.MaxWatch {
		p := fmt.Sprintf("/var/mb%02d", i)
		watch = append(watch, p)
		write(t, filepath.Join(root, p), block, 0o644)
	}
	base := baseline(t, root, watch...)
	a, _ := diffWith(t, root, []checks.Check{spend}, watch, base)
	if want := []checks.Change{ch("/var/mb15", "changed")}; !reflect.DeepEqual(a.Changes, want) {
		t.Fatalf("changes %+v, want %+v", a.Changes, want)
	}
}

// Content that cannot be read at an unchanged size is changed with no lines, with or without baseline lines.
func TestDiffUnreadableContent(t *testing.T) {
	root, _ := fixture(t)
	write(t, filepath.Join(root, "var/big"), strings.Repeat("b", linediff.MaxBytes+1), 0o644)
	watch := []string{"/etc/motd", "/var/big"}
	base := baseline(t, root, watch...)
	old := sysRead
	sysRead = func(int, []byte) (int, error) { return 0, unix.EIO }
	defer func() { sysRead = old }()
	got, _ := diffOf(t, root, watch, base)
	if want := []checks.Change{ch("/etc/motd", "changed"), ch("/var/big", "changed")}; !reflect.DeepEqual(got, want) {
		t.Fatalf("changes %+v, want %+v", got, want)
	}
}

// A watch path whose parent cannot be resolved (a loop, an escape, an error) is removed, never silent.
func TestDiffUnresolvedParent(t *testing.T) {
	for _, e := range []error{unix.ELOOP, unix.EXDEV, unix.EIO} {
		t.Run(e.Error(), func(t *testing.T) {
			root, _ := fixture(t)
			base := baseline(t, root, "/srv/shared/a", "/etc/motd")
			old := openat2
			openat2 = func(dir int, p string, how *unix.OpenHow) (int, error) {
				if p == "srv/shared" {
					return -1, e
				}
				return old(dir, p, how)
			}
			defer func() { openat2 = old }()
			got, _ := diffOf(t, root, []string{"/srv/shared/a", "/etc/motd"}, base)
			if want := []checks.Change{ch("/srv/shared/a", "removed")}; !reflect.DeepEqual(got, want) {
				t.Fatalf("changes %+v, want %+v", got, want)
			}
		})
	}
}

// With nested watch paths, which validation refuses, the diff still never repeats a (path, kind).
func TestDiffNeverRepeatsAChange(t *testing.T) {
	root, _ := fixture(t)
	watch := []string{"/srv/shared", "/srv/shared/a"}
	base := baseline(t, root, watch...)
	write(t, filepath.Join(root, "srv/shared/a"), "A", 0o644)
	must(t, unix.Chmod(filepath.Join(root, "srv/shared/a"), 0o600))
	raw, err := json.Marshal(checks.Request{Version: checks.Version, Watch: watch, Baseline: base})
	must(t, err)
	if _, err := checks.ParseRequest(raw); err == nil || !strings.Contains(err.Error(), "inside watch path") {
		t.Fatalf("nested watch paths accepted: %v", err)
	}
	d, err := openDisk(root)
	must(t, err)
	defer d.close()
	got := d.diff(watch, base)
	want := []checks.Change{ch("/srv/shared/a", "changed", 1, 1), ch("/srv/shared/a", "mode")}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("changes %+v, want %+v", got, want)
	}
}

// R81's defend step sends watch paths and their baseline only: the answer has no results.
func TestDiffWatchOnly(t *testing.T) {
	root, _ := fixture(t)
	base := baseline(t, root, "/etc/motd")
	must(t, unix.Chmod(filepath.Join(root, "etc/motd"), 0o600))
	a, raw := diffWith(t, root, nil, []string{"/etc/motd"}, base)
	if len(a.Results) != 0 || !bytes.Contains(raw, []byte(`"results":[]`)) {
		t.Fatalf("results in a watch-only answer: %s", raw)
	}
	if want := []checks.Change{ch("/etc/motd", "mode")}; !reflect.DeepEqual(a.Changes, want) {
		t.Fatalf("changes %+v, want %+v", a.Changes, want)
	}
}

// Sixteen watched directories with four long added names each pass 16 KiB: changes go from the end, the
// answer parses, and a second run drops the same ones.
func TestDiffTrimmed(t *testing.T) {
	root, _ := fixture(t)
	var watch []string
	for i := range 16 {
		dir := fmt.Sprintf("/srv/%02d%s", i, strings.Repeat("d", 200))
		watch = append(watch, dir)
		must(t, os.Mkdir(filepath.Join(root, dir), 0o755))
	}
	base := baseline(t, root, watch...)
	var all []checks.Change
	for _, dir := range watch {
		for j := range 4 {
			name := fmt.Sprintf("%d%s", j, strings.Repeat("<", 119))
			write(t, filepath.Join(root, dir, name), "", 0o644)
			all = append(all, ch(dir+"/"+name, "added"))
		}
	}
	got, raw := diffOf(t, root, watch, base)
	again, _ := diffOf(t, root, watch, base)
	if len(raw) > checks.MaxAnswerBytes || len(got) == 0 || len(got) >= len(all) {
		t.Fatalf("answer %d bytes with %d of %d changes", len(raw), len(got), len(all))
	}
	if !reflect.DeepEqual(got, all[:len(got)]) || !reflect.DeepEqual(got, again) {
		t.Fatalf("trim kept %d changes that are not the first ones, or differs between runs", len(got))
	}
	t.Logf("kept %d of %d changes in %d bytes", len(got), len(all), len(raw))
}

// fit keeps an answer of exactly 16 KiB, newline included, and drops the last change from one byte more;
// a shorter run keeps the same changes.
func TestFitBoundary(t *testing.T) {
	a := func(pad int) *checks.Answer {
		return &checks.Answer{Version: 1, Results: []checks.Result{{ID: "a", Passed: true, Reason: "ok"}},
			Changes: []checks.Change{ch("/srv/x", "added"), ch("/srv/"+strings.Repeat("y", pad), "added")}}
	}
	plain, err := json.Marshal(withDuration(a(0), maxDurationMS))
	must(t, err)
	exact := checks.MaxAnswerBytes - 1 - len(plain)
	for _, tc := range []struct {
		pad, changes int
		ms           int64
	}{{exact, 2, maxDurationMS}, {exact + 1, 1, maxDurationMS}, {exact, 2, 3}, {exact + 1, 1, 3}} {
		out, err := fit(a(tc.pad), tc.ms)
		must(t, err)
		var back checks.Answer
		must(t, json.Unmarshal(out, &back))
		if len(back.Changes) != tc.changes || len(out) > checks.MaxAnswerBytes || out[len(out)-1] != '\n' || back.DurationMS != tc.ms {
			t.Fatalf("pad %d, %d ms: %d bytes, %d changes, want %d", tc.pad, tc.ms, len(out), len(back.Changes), tc.changes)
		}
		if tc.changes == 2 && tc.ms == maxDurationMS && len(out) != checks.MaxAnswerBytes {
			t.Fatalf("exact fit is %d bytes", len(out))
		}
	}
}

func withDuration(a *checks.Answer, ms int64) *checks.Answer {
	a.DurationMS = ms
	return a
}

// The worst case the request allows: a baseline of 60,000 empty lines against 64 KiB of newlines changed
// in the middle, and fifteen 1 MiB hash-only files of the same size, read and hashed in full.
func TestDiffWorstCaseTiming(t *testing.T) {
	root, _ := fixture(t)
	watch := []string{"/var/lines"}
	write(t, filepath.Join(root, "var/lines"), strings.Repeat("\n", 60000), 0o644)
	block := strings.Repeat("z", maxFileBytes)
	for i := range 15 {
		p := fmt.Sprintf("/var/mb%d", i)
		watch = append(watch, p)
		write(t, filepath.Join(root, p), block, 0o644)
	}
	base := baseline(t, root, watch...)
	lines := []byte(strings.Repeat("\n", linediff.MaxBytes))
	lines[linediff.MaxBytes/2] = 'x'
	write(t, filepath.Join(root, "var/lines"), string(lines), 0o644)
	for i := range 15 {
		write(t, filepath.Join(root, fmt.Sprintf("var/mb%d", i)), block[1:]+"y", 0o644)
	}
	start := time.Now()
	got, _ := diffOf(t, root, watch, base)
	took := time.Since(start)
	t.Logf("16 watch paths, 15 MiB hashed, 65,536 lines spanned: %v", took)
	if len(got) != 16 || got[0].Kind != "changed" || got[0].From != linediff.MaxBytes/2+1 || got[0].To < got[0].From {
		t.Fatalf("changes %+v", got[:min(2, len(got))])
	}
	if took > 10*time.Second {
		t.Fatalf("took %v", took)
	}
}
