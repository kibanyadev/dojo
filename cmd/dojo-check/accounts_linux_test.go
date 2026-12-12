package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/kibanyadev/dojo/internal/exam/checks"
)

const (
	passwdFile = "root:x:0:0:root:/root:/bin/bash\n" +
		"bob:x:1000:1000::/home/bob:/bin/bash\n" +
		"amy:x:1001:1001::/home/amy:/usr/sbin/nologin\n" +
		"carl:x:1002:1002::/home/carl:/bin/sh\n"
	groupFile  = "root:x:0:\nlp:x:7:\nfinance:x:2000:bob,carl\namy:x:1001:\n"
	shadowFile = "root:*:19000:0:99999:7:::\n" +
		"bob:$6$HASHMARK$abcdef:19000:0:99999:7:::\n" +
		"amy:!$6$HASHMARK$abcdef:19000:0:99999:7:::\n"
)

// accountsFixture is fixture plus the guest's account files, with tester and testers naming the ids the
// test files belong to.
func accountsFixture(t *testing.T) (root, outside string) {
	t.Helper()
	root, outside = fixture(t)
	var st syscall.Stat_t
	if err := syscall.Stat(filepath.Join(root, "etc/app.conf"), &st); err != nil {
		t.Fatal(err)
	}
	u, g := strconv.Itoa(int(st.Uid)), strconv.Itoa(int(st.Gid))
	write(t, filepath.Join(root, "etc/passwd"), passwdFile+"tester:x:"+u+":"+g+"::/:/bin/sh\n", 0o644)
	write(t, filepath.Join(root, "etc/group"), groupFile+"testers:x:"+g+":\n", 0o644)
	write(t, filepath.Join(root, "etc/shadow"), shadowFile, 0o640)
	return root, outside
}

func userCheck(id string, v checks.User) checks.Check {
	return checks.Check{ID: id, Assertion: checks.Assertion{User: &v}}
}

func groupCheck(id string, v checks.Group) checks.Check {
	return checks.Check{ID: id, Assertion: checks.Assertion{Group: &v}}
}

func unitCheck(id string, v checks.Unit) checks.Check {
	return checks.Check{ID: id, Assertion: checks.Assertion{Unit: &v}}
}

func yes() *bool { b := true; return &b }
func no() *bool  { b := false; return &b }

func TestUser(t *testing.T) {
	root, _ := accountsFixture(t)
	got := ask(t, root,
		userCheck("bob", checks.User{Name: "bob"}),
		userCheck("zed", checks.User{Name: "zed"}),
		userCheck("zed-gone", checks.User{Name: "zed", Exists: no()}),
		userCheck("bob-gone", checks.User{Name: "bob", Exists: no()}),
		userCheck("shell", checks.User{Name: "bob", Shell: "/bin/bash", Home: "/home/bob"}),
		userCheck("shell-bad", checks.User{Name: "bob", Shell: "/bin/sh"}),
		userCheck("home-bad", checks.User{Name: "bob", Home: "/srv"}),
		userCheck("groups", checks.User{Name: "bob", Groups: []string{"finance"}}),
		userCheck("groups-bad", checks.User{Name: "amy", Groups: []string{"finance"}}),
		userCheck("groups-none", checks.User{Name: "bob", Groups: []string{"nope"}}),
		userCheck("primary-not-counted", checks.User{Name: "amy", Groups: []string{"amy"}}),
		userCheck("star-locked", checks.User{Name: "root", Locked: yes()}),
		userCheck("bang-locked", checks.User{Name: "amy", Locked: yes()}),
		userCheck("open", checks.User{Name: "bob", Locked: no()}),
		userCheck("open-bad", checks.User{Name: "bob", Locked: yes()}),
		userCheck("no-shadow-entry", checks.User{Name: "carl", Locked: no()}),
		userCheck("missing-before-shadow", checks.User{Name: "zed", Locked: no()}),
	)
	expect(t, got, map[string]string{
		"bob": "ok", "zed": "missing", "zed-gone": "ok", "bob-gone": "wrong_content", "shell": "ok",
		"shell-bad": "wrong_content", "home-bad": "wrong_content", "groups": "ok", "groups-bad": "wrong_group",
		"groups-none": "wrong_group", "primary-not-counted": "wrong_group", "star-locked": "ok",
		"bang-locked": "ok", "open": "ok", "open-bad": "wrong_content", "no-shadow-entry": "wrong_content",
		"missing-before-shadow": "missing",
	})
}

func TestGroup(t *testing.T) {
	root, _ := accountsFixture(t)
	got := ask(t, root,
		groupCheck("there", checks.Group{Name: "finance"}),
		groupCheck("missing", checks.Group{Name: "nope"}),
		groupCheck("gone", checks.Group{Name: "nope", Exists: no()}),
		groupCheck("not-gone", checks.Group{Name: "lp", Exists: no()}),
		groupCheck("members", checks.Group{Name: "finance", Members: []string{"carl", "bob"}}),
		groupCheck("members-bad", checks.Group{Name: "finance", Members: []string{"amy"}}),
		groupCheck("members-missing", checks.Group{Name: "nope", Members: []string{"amy"}}),
	)
	expect(t, got, map[string]string{
		"there": "ok", "missing": "missing", "gone": "ok", "not-gone": "wrong_content", "members": "ok",
		"members-bad": "wrong_content", "members-missing": "missing",
	})
}

func TestIsNames(t *testing.T) {
	root, _ := accountsFixture(t)
	got := ask(t, root,
		isCheck("names", "/etc/app.conf", checks.Is{Owner: "tester", Group: "testers"}),
		isCheck("owner-bad", "/etc/app.conf", checks.Is{Owner: "bob"}),
		isCheck("owner-unknown", "/etc/app.conf", checks.Is{Owner: "ghost"}),
		isCheck("group-bad", "/etc/app.conf", checks.Is{Group: "lp"}),
		isCheck("group-unknown", "/etc/app.conf", checks.Is{Group: "ghost"}),
		isCheck("type-first", "/etc/app.conf", checks.Is{Type: "dir", Owner: "tester"}),
	)
	expect(t, got, map[string]string{
		"names": "ok", "owner-bad": "wrong_owner", "owner-unknown": "wrong_owner", "group-bad": "wrong_group",
		"group-unknown": "wrong_group", "type-first": "wrong_type",
	})
}

func symlink(t *testing.T, target, p string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, p); err != nil {
		t.Fatal(err)
	}
}

func TestUnit(t *testing.T) {
	root, outside := fixture(t)
	sys := filepath.Join(root, "etc/systemd/system")
	symlink(t, "/etc/systemd/system/nightly-sync.service", filepath.Join(sys, "multi-user.target.wants/nightly-sync.service"))
	symlink(t, "/lib/systemd/system/b.timer", filepath.Join(sys, "timers.target.requires/b.timer"))
	symlink(t, "/dev/null", filepath.Join(sys, "masked.service"))
	symlink(t, "../../../dev/null", filepath.Join(sys, "relmask.service"))
	write(t, filepath.Join(sys, "nightly-sync.service"), "[Service]\n", 0o644)
	write(t, filepath.Join(sys, "fake.target.wants/filed.service"), "", 0o644)
	symlink(t, "/x", filepath.Join(root, "srv/wants/linky.service"))
	symlink(t, "/srv/wants", filepath.Join(sys, "linked.target.wants"))
	symlink(t, "/x", filepath.Join(outside, "wants/esc.service"))
	symlink(t, filepath.Join(outside, "wants"), filepath.Join(sys, "escape.target.wants"))
	got := ask(t, root,
		unitCheck("enabled", checks.Unit{Name: "nightly-sync.service", Enabled: yes()}),
		unitCheck("required", checks.Unit{Name: "b.timer", Enabled: yes()}),
		unitCheck("not-enabled", checks.Unit{Name: "other.service", Enabled: yes()}),
		unitCheck("disabled", checks.Unit{Name: "other.service", Enabled: no()}),
		unitCheck("disabled-bad", checks.Unit{Name: "nightly-sync.service", Enabled: no()}),
		unitCheck("regular-file", checks.Unit{Name: "filed.service", Enabled: yes()}),
		unitCheck("linked-wants", checks.Unit{Name: "linky.service", Enabled: yes()}),
		unitCheck("escaped-wants", checks.Unit{Name: "esc.service", Enabled: yes()}),
		unitCheck("masked", checks.Unit{Name: "masked.service", Masked: yes()}),
		unitCheck("masked-both", checks.Unit{Name: "masked.service", Masked: yes(), Enabled: no()}),
		unitCheck("relative-mask", checks.Unit{Name: "relmask.service", Masked: yes()}),
		unitCheck("unmasked", checks.Unit{Name: "nightly-sync.service", Masked: no()}),
		unitCheck("unmasked-bad", checks.Unit{Name: "nightly-sync.service", Masked: yes()}),
		unitCheck("no-file", checks.Unit{Name: "none.service", Masked: no()}),
		checks.Check{ID: "any", Any: []checks.Assertion{
			{Path: "/etc/motd", Absent: yes()},
			{Unit: &checks.Unit{Name: "nightly-sync.service", Enabled: yes()}},
		}},
	)
	expect(t, got, map[string]string{
		"enabled": "ok", "required": "ok", "not-enabled": "wrong_content", "disabled": "ok",
		"disabled-bad": "wrong_content", "regular-file": "wrong_content", "linked-wants": "wrong_content",
		"escaped-wants": "wrong_content", "masked": "ok", "masked-both": "ok", "relative-mask": "wrong_content",
		"unmasked": "ok", "unmasked-bad": "wrong_content", "no-file": "ok", "any": "ok",
	})
}

func TestUnitDirShapes(t *testing.T) {
	root, _ := fixture(t)
	none := ask(t, root,
		unitCheck("on", checks.Unit{Name: "a.service", Enabled: yes()}),
		unitCheck("off", checks.Unit{Name: "a.service", Enabled: no(), Masked: no()}),
	)
	expect(t, none, map[string]string{"on": "wrong_content", "off": "ok"})

	symlink(t, "/srv/units", filepath.Join(root, "etc/systemd/system"))
	symlink(t, "/x", filepath.Join(root, "srv/units/multi-user.target.wants/a.service"))
	linked := ask(t, root,
		unitCheck("on", checks.Unit{Name: "a.service", Enabled: yes()}),
		unitCheck("off", checks.Unit{Name: "a.service", Masked: no()}),
	)
	expect(t, linked, map[string]string{"on": "wrong_type", "off": "wrong_type"})
}

func TestHostileAccounts(t *testing.T) {
	user := userCheck("user", checks.User{Name: "bob"})
	gone := userCheck("gone", checks.User{Name: "zed", Exists: no()})
	owner := isCheck("owner", "/etc/app.conf", checks.Is{Owner: "tester"})
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, root, outside string)
		want  string
	}{
		{"symlink out of root", func(t *testing.T, root, outside string) {
			write(t, filepath.Join(outside, "passwd"), passwdFile, 0o644)
			replaceLink(t, filepath.Join(outside, "passwd"), filepath.Join(root, "etc/passwd"))
		}, "not_regular"},
		{"symlink in root", func(t *testing.T, root, _ string) {
			write(t, filepath.Join(root, "srv/passwd"), passwdFile, 0o644)
			replaceLink(t, "/srv/passwd", filepath.Join(root, "etc/passwd"))
		}, "not_regular"},
		{"missing", func(t *testing.T, root, _ string) {
			if err := os.Remove(filepath.Join(root, "etc/passwd")); err != nil {
				t.Fatal(err)
			}
		}, "missing"},
		{"fifo", func(t *testing.T, root, _ string) {
			p := filepath.Join(root, "etc/passwd")
			if err := os.Remove(p); err != nil {
				t.Fatal(err)
			}
			if err := unix.Mkfifo(p, 0o644); err != nil {
				t.Fatal(err)
			}
		}, "not_regular"},
		{"oversize", func(t *testing.T, root, _ string) {
			if err := os.Truncate(filepath.Join(root, "etc/passwd"), maxFileBytes+1); err != nil {
				t.Fatal(err)
			}
		}, "too_large"},
		{"NUL", func(t *testing.T, root, _ string) {
			write(t, filepath.Join(root, "etc/passwd"), "bob:x:1000:1000::/home/bob:/bin/bash\x00\n", 0o644)
		}, "unreadable"},
		{"huge id", func(t *testing.T, root, _ string) {
			write(t, filepath.Join(root, "etc/passwd"), "bob:x:99999999999999999999:1000::/home/bob:/bin/bash\n", 0o644)
		}, "unreadable"},
		{"too many lines", func(t *testing.T, root, _ string) {
			write(t, filepath.Join(root, "etc/passwd"), strings.Repeat("bob:x:1:1::/:/bin/sh\n", 10001), 0o644)
		}, "unreadable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, outside := accountsFixture(t)
			tc.setup(t, root, outside)
			got := ask(t, root, user, gone, owner)
			expect(t, got, map[string]string{"user": tc.want, "gone": tc.want, "owner": tc.want})
		})
	}
}

func replaceLink(t *testing.T, target, p string) {
	t.Helper()
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	symlink(t, target, p)
}

// A broken shadow touches only the locked checks: it is read when one needs it and never otherwise.
func TestShadowReadOnlyWhenNeeded(t *testing.T) {
	root, outside := accountsFixture(t)
	write(t, filepath.Join(outside, "shadow"), shadowFile, 0o644)
	replaceLink(t, filepath.Join(outside, "shadow"), filepath.Join(root, "etc/shadow"))
	got := ask(t, root,
		userCheck("user", checks.User{Name: "bob", Shell: "/bin/bash"}),
		userCheck("locked", checks.User{Name: "bob", Locked: no()}),
	)
	expect(t, got, map[string]string{"user": "ok", "locked": "not_regular"})
}

func TestShadowNeverPrinted(t *testing.T) {
	for _, body := range []string{shadowFile, shadowFile + "eve:$6$HASHMARK:1\n"} {
		root, _ := accountsFixture(t)
		write(t, filepath.Join(root, "etc/shadow"), body, 0o640)
		cs := []checks.Check{
			userCheck("a", checks.User{Name: "bob", Locked: yes()}),
			userCheck("b", checks.User{Name: "amy", Locked: yes()}),
			{ID: "c", Assertion: checks.Assertion{Path: "/etc/shadow", Text: &checks.Text{HasLine: "x"}}},
		}
		for i := range cs {
			cs[i].Item = "fixes"
		}
		raw, err := json.Marshal(checks.Request{Version: checks.Version, Checks: cs})
		if err != nil {
			t.Fatal(err)
		}
		req, err := checks.ParseRequest(raw)
		if err != nil {
			t.Fatal(err)
		}
		var out, errOut bytes.Buffer
		if code := run(bytes.NewReader(raw), &out, &errOut, root, time.Now()); code != 0 {
			t.Fatalf("exit %d: %s", code, errOut.String())
		}
		if _, err := checks.ParseAnswer(out.Bytes(), req); err != nil {
			t.Fatalf("answer refused: %v", err)
		}
		for _, s := range []string{out.String(), errOut.String()} {
			if strings.Contains(s, "HASHMARK") || strings.Contains(s, "$6$") || strings.Contains(s, "19000") {
				t.Fatalf("shadow content printed: %q", s)
			}
		}
	}
}

// Each account file is read once per run, so many checks spend its bytes once.
func TestAccountFilesReadOnce(t *testing.T) {
	root, _ := accountsFixture(t)
	d, err := openDisk(root)
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	for range 3 {
		c := userCheck("u", checks.User{Name: "bob", Groups: []string{"finance"}, Locked: no()})
		if r := d.check(&c); r != checks.ReasonOK {
			t.Fatalf("reason %q", r)
		}
	}
	var size int
	for _, f := range []string{"etc/passwd", "etc/group", "etc/shadow"} {
		b, err := os.ReadFile(filepath.Join(root, f))
		if err != nil {
			t.Fatal(err)
		}
		size += len(b)
	}
	if d.read != size {
		t.Fatalf("read %d bytes, want %d", d.read, size)
	}
}
