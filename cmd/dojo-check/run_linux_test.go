package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/kibanyadev/dojo/internal/exam/checks"
)

// fixture writes the run I set under root/evidence and a secret beside it that no check may read.
func fixture(t *testing.T) (root, outside string) {
	t.Helper()
	base := t.TempDir()
	root, outside = filepath.Join(base, "evidence"), filepath.Join(base, "outside")
	files := map[string]string{
		"etc/motd":         "guest-host\n",
		"etc/app.conf":     "# app\nAccepting Yes   \nport = 8080\n\n",
		"srv/shared/a":     "a",
		"srv/shared/b":     "b",
		"opt/empty":        "",
		"usr/local/script": "#!/bin/sh\n",
	}
	for p, body := range files {
		write(t, filepath.Join(root, p), body, 0o644)
	}
	write(t, filepath.Join(outside, "secret"), "CHECKER-SECRET\n", 0o644)
	links := map[string]string{
		"srv/abs":      filepath.Join(outside, "secret"),
		"srv/absdir":   outside,
		"srv/rel":      "../../../../../../../../outside/secret",
		"srv/reldir":   "../../../../../../../../outside",
		"srv/dirlink":  "/etc",
		"srv/loop":     "loop",
		"srv/ping":     "pong",
		"srv/pong":     "ping",
		"srv/magic":    "/proc/self/root",
		"srv/dangling": "/nowhere",
		"srv/hostlink": "/etc/motd",
	}
	for p, target := range links {
		if err := os.Symlink(target, filepath.Join(root, p)); err != nil {
			t.Fatal(err)
		}
	}
	if err := unix.Mkfifo(filepath.Join(root, "srv/fifo"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := unix.Chmod(filepath.Join(root, "srv/shared"), 0o2770); err != nil {
		t.Fatal(err)
	}
	if err := unix.Chmod(filepath.Join(root, "usr/local/script"), 0o4755); err != nil {
		t.Fatal(err)
	}
	return root, outside
}

func write(t *testing.T, p, body string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}

// ask runs the checks through run and returns each id's reason, after ParseAnswer accepts the output.
func ask(t *testing.T, root string, cs ...checks.Check) map[string]string {
	t.Helper()
	for i := range cs {
		if cs[i].ID == "" {
			cs[i].ID = fmt.Sprintf("c%d", i)
		}
		cs[i].Item = "fixes"
	}
	raw, err := json.Marshal(checks.Request{Version: checks.Version, Checks: cs})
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
	if bytes.Contains(out.Bytes(), []byte("SECRET")) {
		t.Fatal("the answer carries file content")
	}
	got := map[string]string{}
	for _, r := range a.Results {
		got[r.ID] = r.Reason
	}
	return got
}

func on(path string) checks.Assertion { return checks.Assertion{Path: path} }

func isCheck(id, path string, v checks.Is) checks.Check {
	a := on(path)
	a.Is = &v
	return checks.Check{ID: id, Assertion: a}
}

func textCheck(id, path string, v checks.Text) checks.Check {
	a := on(path)
	a.Text = &v
	return checks.Check{ID: id, Assertion: a}
}

func dirCheck(id, path string, v checks.Dir) checks.Check {
	a := on(path)
	a.Dir = &v
	return checks.Check{ID: id, Assertion: a}
}

func absentCheck(id, path string) checks.Check {
	a, yes := on(path), true
	a.Absent = &yes
	return checks.Check{ID: id, Assertion: a}
}

func expect(t *testing.T, got, want map[string]string) {
	t.Helper()
	for id, w := range want {
		if got[id] != w {
			t.Errorf("%s: reason %q, want %q", id, got[id], w)
		}
	}
}

func i64(n int64) *int64 { return &n }

func TestIs(t *testing.T) {
	root, _ := fixture(t)
	var st syscall.Stat_t
	if err := syscall.Stat(filepath.Join(root, "etc/app.conf"), &st); err != nil {
		t.Fatal(err)
	}
	uid, gid := strconv.Itoa(int(st.Uid)), strconv.Itoa(int(st.Gid))
	sum := sha256.Sum256([]byte("guest-host\n"))
	got := ask(t, root,
		isCheck("file", "/etc/app.conf", checks.Is{Type: "file", Owner: uid, Group: gid, Mode: "0644"}),
		isCheck("dir", "/srv/shared", checks.Is{Type: "dir", Mode: "2770", ModeClear: "0007"}),
		isCheck("setuid", "/usr/local/script", checks.Is{Mode: "4755"}),
		isCheck("type", "/etc/app.conf", checks.Is{Type: "dir"}),
		isCheck("owner", "/etc/app.conf", checks.Is{Owner: strconv.Itoa(int(st.Uid) + 1)}),
		isCheck("group", "/etc/app.conf", checks.Is{Group: strconv.Itoa(int(st.Gid) + 1)}),
		isCheck("huge-id", "/etc/app.conf", checks.Is{Owner: "9999999999"}),
		isCheck("mode", "/etc/app.conf", checks.Is{Mode: "0600"}),
		isCheck("clear", "/etc/app.conf", checks.Is{ModeClear: "0004"}),
		isCheck("size", "/etc/motd", checks.Is{MinSize: i64(11), MaxSize: i64(11)}),
		isCheck("small", "/etc/motd", checks.Is{MinSize: i64(12)}),
		isCheck("big", "/etc/motd", checks.Is{MaxSize: i64(10)}),
		isCheck("sha", "/etc/motd", checks.Is{SHA256: hex.EncodeToString(sum[:])}),
		isCheck("sha-bad", "/etc/app.conf", checks.Is{SHA256: hex.EncodeToString(sum[:])}),
		isCheck("sha-dir", "/srv/shared", checks.Is{SHA256: hex.EncodeToString(sum[:])}),
		isCheck("link", "/srv/dirlink", checks.Is{Type: "symlink", Target: "/etc"}),
		isCheck("link-bad", "/srv/dirlink", checks.Is{Target: "/etc/"}),
		isCheck("target-file", "/etc/app.conf", checks.Is{Target: "/etc"}),
		isCheck("missing", "/etc/nope", checks.Is{Type: "file"}),
		isCheck("missing-parent", "/etc/nope/x", checks.Is{Type: "file"}),
		isCheck("file-parent", "/etc/motd/x", checks.Is{Type: "file"}),
	)
	expect(t, got, map[string]string{
		"file": "ok", "dir": "ok", "setuid": "ok", "type": "wrong_type", "owner": "wrong_owner",
		"group": "wrong_group", "huge-id": "wrong_owner", "mode": "wrong_mode", "clear": "wrong_mode",
		"size": "ok", "small": "wrong_size", "big": "wrong_size", "sha": "ok", "sha-bad": "wrong_content",
		"sha-dir": "not_regular", "link": "ok", "link-bad": "wrong_target", "target-file": "wrong_type",
		"missing": "missing", "missing-parent": "missing", "file-parent": "missing",
	})
}

func TestAbsent(t *testing.T) {
	root, _ := fixture(t)
	got := ask(t, root,
		absentCheck("gone", "/etc/nope"),
		absentCheck("gone-parent", "/etc/nope/deeper"),
		absentCheck("there", "/etc/motd"),
		absentCheck("dangling", "/srv/dangling"),
		absentCheck("loop", "/srv/loop/x"),
	)
	expect(t, got, map[string]string{
		"gone": "ok", "gone-parent": "ok", "there": "wrong_type", "dangling": "wrong_type", "loop": "loop",
	})
}

func TestText(t *testing.T) {
	root, _ := fixture(t)
	got := ask(t, root,
		textCheck("has", "/etc/app.conf", checks.Text{HasLine: "Accepting Yes"}),
		textCheck("has-not", "/etc/app.conf", checks.Text{HasLine: "Accepting No"}),
		textCheck("lacks", "/etc/app.conf", checks.Text{LacksLine: "Accepting No"}),
		textCheck("lacks-not", "/etc/app.conf", checks.Text{LacksLine: "# app"}),
		textCheck("matches", "/etc/app.conf", checks.Text{Matches: `^port = [0-9]+$`}),
		textCheck("matches-not", "/etc/app.conf", checks.Text{Matches: `^port = 9`}),
		textCheck("lacks-match", "/etc/app.conf", checks.Text{LacksMatch: `^listen`}),
		textCheck("lacks-match-not", "/etc/app.conf", checks.Text{LacksMatch: `^port`}),
		textCheck("no-blank-after-final-newline", "/etc/motd", checks.Text{LacksMatch: `^$`}),
		textCheck("all", "/etc/app.conf", checks.Text{HasLine: "# app", LacksLine: "x", Matches: "8080", LacksMatch: "9090"}),
		textCheck("empty", "/opt/empty", checks.Text{LacksLine: "x"}),
		textCheck("dir", "/srv/shared", checks.Text{HasLine: "a"}),
		textCheck("symlink-leaf", "/srv/hostlink", checks.Text{HasLine: "guest-host"}),
		textCheck("through-dirlink", "/srv/dirlink/motd", checks.Text{HasLine: "guest-host"}),
		textCheck("fifo", "/srv/fifo", checks.Text{HasLine: "x"}),
		textCheck("missing", "/etc/nope", checks.Text{HasLine: "x"}),
	)
	expect(t, got, map[string]string{
		"has": "ok", "has-not": "wrong_content", "lacks": "ok", "lacks-not": "wrong_content", "matches": "ok",
		"matches-not": "wrong_content", "lacks-match": "ok", "lacks-match-not": "wrong_content",
		"no-blank-after-final-newline": "ok", "all": "ok", "empty": "ok", "dir": "not_regular",
		"symlink-leaf": "not_regular", "through-dirlink": "ok", "fifo": "not_regular", "missing": "missing",
	})
}

func TestDir(t *testing.T) {
	root, _ := fixture(t)
	odd := filepath.Join(root, "var/odd")
	for _, n := range []string{"plain", "line\nbreak", "\xff\xfe", "tab\there"} {
		write(t, filepath.Join(odd, n), "", 0o644)
	}
	got := ask(t, root,
		dirCheck("has", "/srv/shared", checks.Dir{Has: []string{"a", "b"}}),
		dirCheck("has-not", "/srv/shared", checks.Dir{Has: []string{"c"}}),
		dirCheck("lacks", "/srv/shared", checks.Dir{Lacks: []string{"c"}}),
		dirCheck("lacks-not", "/srv/shared", checks.Dir{Lacks: []string{"a"}}),
		dirCheck("only", "/srv/shared", checks.Dir{Only: []string{"b", "a"}}),
		dirCheck("only-not", "/srv/shared", checks.Dir{Only: []string{"a"}}),
		dirCheck("only-empty", "/srv/shared", checks.Dir{Only: []string{}}),
		dirCheck("only-dup", "/srv/shared", checks.Dir{Only: []string{"a", "a"}}),
		dirCheck("odd-names", "/var/odd", checks.Dir{Has: []string{"plain"}, Lacks: []string{"other"}}),
		dirCheck("odd-only", "/var/odd", checks.Dir{Only: []string{"plain"}}),
		dirCheck("file", "/etc/motd", checks.Dir{Has: []string{"a"}}),
		dirCheck("symlink-leaf", "/srv/dirlink", checks.Dir{Has: []string{"motd"}}),
	)
	expect(t, got, map[string]string{
		"has": "ok", "has-not": "wrong_content", "lacks": "ok", "lacks-not": "wrong_content", "only": "ok",
		"only-not": "wrong_content", "only-empty": "wrong_content", "odd-names": "ok", "odd-only": "wrong_content",
		"file": "wrong_type", "symlink-leaf": "wrong_type", "only-dup": "wrong_content",
	})
}

func TestAny(t *testing.T) {
	root, _ := fixture(t)
	alt := func(path string, v checks.Is) checks.Assertion {
		a := on(path)
		a.Is = &v
		return a
	}
	got := ask(t, root,
		checks.Check{ID: "second", Any: []checks.Assertion{alt("/srv/shared", checks.Is{Mode: "2750"}), alt("/srv/shared", checks.Is{Mode: "2770"})}},
		checks.Check{ID: "first-reason", Any: []checks.Assertion{alt("/srv/nope", checks.Is{Type: "dir"}), alt("/srv/shared", checks.Is{Mode: "0777"})}},
	)
	expect(t, got, map[string]string{"second": "ok", "first-reason": "missing"})
}

// TestHostileTree is the spike's run I set: nothing escapes the root, nothing blocks, every refusal has its reason.
func TestHostileTree(t *testing.T) {
	root, _ := fixture(t)
	done := make(chan map[string]string)
	go func() {
		done <- ask(t, root,
			textCheck("abs-leaf", "/srv/abs", checks.Text{HasLine: "CHECKER-SECRET"}),
			isCheck("abs-leaf-is", "/srv/abs", checks.Is{Type: "symlink"}),
			textCheck("abs-parent", "/srv/absdir/secret", checks.Text{HasLine: "CHECKER-SECRET"}),
			textCheck("rel-leaf", "/srv/rel", checks.Text{HasLine: "CHECKER-SECRET"}),
			textCheck("rel-parent", "/srv/reldir/secret", checks.Text{HasLine: "CHECKER-SECRET"}),
			isCheck("loop-parent", "/srv/loop/x", checks.Is{Type: "file"}),
			isCheck("pingpong-parent", "/srv/ping/x", checks.Is{Type: "file"}),
			isCheck("loop-leaf", "/srv/loop", checks.Is{Type: "symlink", Target: "loop"}),
			isCheck("magic-parent", "/srv/magic/etc", checks.Is{Type: "dir"}),
			isCheck("fifo", "/srv/fifo", checks.Is{Type: "file"}),
			isCheck("fifo-sha", "/srv/fifo", checks.Is{SHA256: strings.Repeat("0", 64)}),
		)
	}()
	var got map[string]string
	select {
	case got = <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("the checker blocked")
	}
	expect(t, got, map[string]string{
		"abs-leaf": "not_regular", "abs-leaf-is": "ok", "abs-parent": "missing", "rel-leaf": "not_regular",
		"rel-parent": "missing", "loop-parent": "loop", "pingpong-parent": "loop", "loop-leaf": "ok",
		"magic-parent": "missing", "fifo": "wrong_type", "fifo-sha": "not_regular",
	})
}

// TestMagicLinkRefused resolves through a real magic link (/proc/self/root): RESOLVE_NO_MAGICLINKS makes it loop.
func TestMagicLinkRefused(t *testing.T) {
	d, err := openDisk("/proc/self")
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	if _, r := d.lstat("/root/etc"); r != checks.ReasonLoop {
		t.Fatalf("reason %q, want loop", r)
	}
	if _, r := d.lstat("/cwd/x"); r != checks.ReasonLoop {
		t.Fatalf("reason %q, want loop", r)
	}
}

func TestDeviceNode(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("mknod needs root")
	}
	root, _ := fixture(t)
	if err := unix.Mknod(filepath.Join(root, "srv/null"), unix.S_IFCHR|0o666, int(unix.Mkdev(1, 3))); err != nil {
		t.Fatal(err)
	}
	if err := unix.Chmod(filepath.Join(root, "srv/null"), 0o666); err != nil {
		t.Fatal(err)
	}
	got := ask(t, root,
		textCheck("text", "/srv/null", checks.Text{HasLine: "x"}),
		isCheck("is", "/srv/null", checks.Is{Type: "file"}),
		isCheck("mode", "/srv/null", checks.Is{Mode: "0666"}),
	)
	expect(t, got, map[string]string{"text": "not_regular", "is": "wrong_type", "mode": "ok"})
}

func TestUnreadable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a 0000 file")
	}
	root, _ := fixture(t)
	write(t, filepath.Join(root, "root/locked/secret"), "x\n", 0o644)
	write(t, filepath.Join(root, "root/closed"), "x\n", 0o000)
	if err := os.Chmod(filepath.Join(root, "root/locked"), 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(root, "root/locked"), 0o755) })
	got := ask(t, root,
		textCheck("file", "/root/closed", checks.Text{HasLine: "x"}),
		isCheck("parent", "/root/locked/secret", checks.Is{Type: "file"}),
		dirCheck("dir", "/root/locked", checks.Dir{Has: []string{"secret"}}),
	)
	expect(t, got, map[string]string{"file": "unreadable", "parent": "unreadable", "dir": "unreadable"})
}

// TestSwappedLeaf replaces a file between the lstat and the open: the open or the inode compare refuses it.
func TestSwappedLeaf(t *testing.T) {
	root, _ := fixture(t)
	d, err := openDisk(root)
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	for _, swap := range []func(p string) error{
		func(p string) error { _ = os.Remove(p); return os.Symlink("/etc/motd", p) },
		func(p string) error {
			if err := os.WriteFile(p+".new", []byte("other\n"), 0o644); err != nil {
				return err
			}
			return os.Rename(p+".new", p)
		},
		func(p string) error { _ = os.Remove(p); return unix.Mkfifo(p, 0o644) },
	} {
		write(t, filepath.Join(root, "etc/swap"), "first\n", 0o644)
		n, r := d.lstat("/etc/swap")
		if r != "" {
			t.Fatal(r)
		}
		if err := swap(filepath.Join(root, "etc/swap")); err != nil {
			t.Fatal(err)
		}
		if _, r := d.readFile(n); r != checks.ReasonUnreadable {
			t.Errorf("reason %q, want unreadable", r)
		}
		n.close()
		_ = os.Remove(filepath.Join(root, "etc/swap"))
	}
}

func TestFileCaps(t *testing.T) {
	root, _ := fixture(t)
	huge := filepath.Join(root, "var/huge")
	write(t, huge, "", 0o644)
	if err := os.Truncate(huge, 10<<30); err != nil {
		t.Fatal(err)
	}
	var cs []checks.Check
	cs = append(cs, textCheck("huge", "/var/huge", checks.Text{HasLine: "x"}),
		isCheck("huge-sha", "/var/huge", checks.Is{SHA256: strings.Repeat("0", 64)}),
		isCheck("huge-size", "/var/huge", checks.Is{MinSize: i64(10 << 30)}))
	block := strings.Repeat("x", maxFileBytes-1) + "\n"
	for i := range 17 {
		write(t, filepath.Join(root, fmt.Sprintf("var/mb%d", i)), block, 0o644)
		cs = append(cs, textCheck(fmt.Sprintf("mb%d", i), fmt.Sprintf("/var/mb%d", i), checks.Text{LacksLine: "y"}))
	}
	got := ask(t, root, cs...)
	want := map[string]string{"huge": "too_large", "huge-sha": "too_large", "huge-size": "ok", "mb16": "limit"}
	for i := range 16 {
		want[fmt.Sprintf("mb%d", i)] = "ok"
	}
	expect(t, got, want)
}

func TestEntryCaps(t *testing.T) {
	root, _ := fixture(t)
	fill := func(dir string, n int) {
		p := filepath.Join(root, dir)
		write(t, filepath.Join(p, "0"), "", 0o644)
		for i := 1; i < n; i++ {
			f, err := os.Create(filepath.Join(p, strconv.Itoa(i)))
			if err != nil {
				t.Fatal(err)
			}
			f.Close()
		}
	}
	fill("var/wide", maxDirEntries+1)
	fill("var/full1", maxDirEntries)
	fill("var/full2", maxDirEntries)
	got := ask(t, root,
		dirCheck("wide", "/var/wide", checks.Dir{Has: []string{"0"}}),
		dirCheck("full1", "/var/full1", checks.Dir{Has: []string{"0"}}),
		dirCheck("full2", "/var/full2", checks.Dir{Has: []string{"0"}}),
		dirCheck("over", "/srv/shared", checks.Dir{Has: []string{"a"}}),
	)
	// wide spends 4,097 of the 10,000, full1 and full2 4,096 each, leaving nothing for shared's two.
	expect(t, got, map[string]string{"wide": "too_many_entries", "full1": "ok", "full2": "limit", "over": "limit"})
}

func TestExitCodes(t *testing.T) {
	root, _ := fixture(t)
	valid := `{"version":1,"checks":[{"id":"a","item":"fixes","path":"/etc/motd","is":{"type":"file"}}],"watch":[],"baseline":{}}`
	for _, tc := range []struct {
		name, in, root string
		want           int
	}{
		{"ok", valid, root, 0},
		{"not json", "{", root, 1},
		{"empty", "", root, 1},
		{"too big", strings.Repeat(" ", checks.MaxRequestBytes+1), root, 1},
		{"user assertion", `{"version":1,"checks":[{"id":"a","item":"fixes","user":{"name":"bob"}}],"watch":[],"baseline":{}}`, root, 0},
		{"group assertion", `{"version":1,"checks":[{"id":"a","item":"fixes","group":{"name":"lp"}}],"watch":[],"baseline":{}}`, root, 0},
		{"unit in any", `{"version":1,"checks":[{"id":"a","item":"fixes","any":[{"path":"/etc/x","absent":true},{"unit":{"name":"x.service","enabled":true}}]}],"watch":[],"baseline":{}}`, root, 0},
		{"owner name", `{"version":1,"checks":[{"id":"a","item":"fixes","path":"/etc/x","is":{"owner":"root"}}],"watch":[],"baseline":{}}`, root, 0},
		{"watch", `{"version":1,"checks":[{"id":"a","item":"fixes","path":"/etc/motd","is":{"type":"file"}}],"watch":["/etc/motd"],"baseline":{"/etc/motd":{"type":"file","mode":"0644","uid":0,"gid":0,"size":11}}}`, root, 0},
		{"watch only", `{"version":1,"watch":["/etc/motd"],"baseline":{"/etc/motd":{"type":"file","mode":"0644","uid":0,"gid":0,"size":11}}}`, root, 0},
		{"neither checks nor watch", `{"version":1,"checks":[],"watch":[],"baseline":{}}`, root, 1},
		{"nested watch", `{"version":1,"watch":["/srv/shared","/srv/shared/a"],"baseline":{"/srv/shared":{"type":"dir","mode":"0755","uid":0,"gid":0,"size":0},"/srv/shared/a":{"type":"file","mode":"0644","uid":0,"gid":0,"size":1}}}`, root, 1},
		{"no evidence", valid, filepath.Join(root, "none"), 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out, errOut bytes.Buffer
			if got := run(strings.NewReader(tc.in), &out, &errOut, tc.root, time.Now()); got != tc.want {
				t.Fatalf("exit %d, want %d (%s)", got, tc.want, errOut.String())
			}
			if tc.want != 0 && out.Len() != 0 {
				t.Fatalf("printed %q on a refusal", out.String())
			}
			if tc.want == 0 {
				req, err := checks.ParseRequest([]byte(tc.in))
				must(t, err)
				if _, err := checks.ParseAnswer(out.Bytes(), req); err != nil {
					t.Fatalf("answer refused: %v\n%s", err, out.String())
				}
			}
		})
	}
}

func TestWatchdog(t *testing.T) {
	code := make(chan int, 1)
	stop := watchdog(10*time.Millisecond, io.Discard, func(c int) { code <- c })
	defer stop()
	select {
	case c := <-code:
		if c != 3 {
			t.Fatalf("exit %d, want 3", c)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the watchdog never fired")
	}
}

// blocked is a stderr nobody reads: a write to it never returns.
type blocked struct{ release chan struct{} }

func (b blocked) Write([]byte) (int, error) { <-b.release; return 0, io.ErrClosedPipe }

func TestWatchdogExitsWithStderrBlocked(t *testing.T) {
	b := blocked{make(chan struct{})}
	defer close(b.release)
	code := make(chan int, 1)
	stop := watchdog(10*time.Millisecond, b, func(c int) { code <- c })
	defer stop()
	select {
	case c := <-code:
		if c != 3 {
			t.Fatalf("exit %d, want 3", c)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the exit waited on a blocked stderr")
	}
}

func TestSafelyExitsFaultOnPanic(t *testing.T) {
	var errOut bytes.Buffer
	if got := safely(func() int { panic("boom") }, &errOut); got != exitFault {
		t.Fatalf("exit %d, want %d", got, exitFault)
	}
	if !strings.Contains(errOut.String(), "boom") {
		t.Errorf("stderr %q does not name the panic", errOut.String())
	}
	if got := safely(func() int { return 1 }, &errOut); got != 1 {
		t.Fatalf("exit %d, want 1 passed through", got)
	}
}

func TestNoOpenat2IsAFault(t *testing.T) {
	root, _ := fixture(t)
	valid := `{"version":1,"checks":[{"id":"a","item":"fixes","path":"/etc/motd","is":{"type":"file"}}],"watch":[],"baseline":{}}`
	for _, e := range []error{unix.ENOSYS, unix.EPERM} {
		t.Run(e.Error(), func(t *testing.T) {
			old := openat2
			openat2 = func(int, string, *unix.OpenHow) (int, error) { return -1, e }
			defer func() { openat2 = old }()
			var out, errOut bytes.Buffer
			if got := run(strings.NewReader(valid), &out, &errOut, root, time.Now()); got != exitFault {
				t.Fatalf("exit %d, want %d (%s)", got, exitFault, errOut.String())
			}
			if out.Len() != 0 {
				t.Fatalf("printed %q on a fault", out.String())
			}
		})
	}
}

// TestFailedReadCountsBytes: bytes read before an error still spend the run's 16 MiB.
func TestFailedReadCountsBytes(t *testing.T) {
	root, _ := fixture(t)
	d, err := openDisk(root)
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	n, r := d.lstat("/etc/motd")
	if r != "" {
		t.Fatal(r)
	}
	defer n.close()
	old := sysRead
	calls := 0
	sysRead = func(fd int, p []byte) (int, error) {
		if calls++; calls == 1 {
			return 7, nil
		}
		return 0, errors.New("EIO")
	}
	defer func() { sysRead = old }()
	if _, r := d.readFile(n); r != checks.ReasonUnreadable {
		t.Fatalf("reason %q, want unreadable", r)
	}
	if d.read != 7 {
		t.Fatalf("counted %d bytes, want 7", d.read)
	}
}

// readFile allocates for the file's size, not the 1 MiB cap.
func TestReadFileAllocatesBySize(t *testing.T) {
	root, _ := fixture(t)
	d, err := openDisk(root)
	must(t, err)
	defer d.close()
	n, r := d.lstat("/etc/motd")
	if r != "" {
		t.Fatal(r)
	}
	defer n.close()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	if _, r := d.readFile(n); r != "" {
		t.Fatal(r)
	}
	runtime.ReadMemStats(&after)
	if got := after.TotalAlloc - before.TotalAlloc; got > 64<<10 {
		t.Fatalf("allocated %d bytes for an 11-byte file", got)
	}
}

// A file that grows after its stat still meets the caps: too_large past 1 MiB, limit past the run's room.
func TestReadFileGrownAfterStat(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		spent      int
	}{{"past 1 MiB", checks.ReasonTooLarge, 0}, {"past the run's room", checks.ReasonLimit, maxReadBytes - 100}} {
		t.Run(tc.name, func(t *testing.T) {
			root, _ := fixture(t)
			d, err := openDisk(root)
			must(t, err)
			defer d.close()
			d.read = tc.spent
			n, r := d.lstat("/etc/motd")
			if r != "" {
				t.Fatal(r)
			}
			defer n.close()
			old := sysRead
			sysRead = func(_ int, p []byte) (int, error) { return len(p), nil }
			defer func() { sysRead = old }()
			if _, r := d.readFile(n); r != tc.want {
				t.Fatalf("reason %q, want %q", r, tc.want)
			}
			if d.read > maxReadBytes {
				t.Fatalf("counted %d bytes, over the run's cap", d.read)
			}
		})
	}
}
