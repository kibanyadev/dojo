package checks_test

import (
	"strings"
	"testing"

	"github.com/kibanyadev/dojo/internal/exam/checks"
)

const valid = `watch: [/etc/cups/printers.conf, /srv/shared]
checks:
  - id: queue-accepts
    item: fixes
    label: "The floor 2 queue accepts jobs"
    path: /etc/cups/printers.conf
    text: {has_line: "Accepting Yes"}
  - id: queue-perms
    item: fixes
    label: "printers.conf kept its owner and mode"
    path: /etc/cups/printers.conf
    is: {type: file, owner: root, group: lp, mode: "0640"}
  - id: share-private
    item: fixes
    label: "Only finance can open /srv/shared"
    any:
      - {path: /srv/shared, is: {type: dir, group: finance, mode: "2770"}}
      - {path: /srv/shared, is: {type: dir, group: finance, mode: "2750"}}
  - id: nightly-on
    item: fixes
    label: "The nightly sync starts at boot"
    unit: {name: nightly-sync.service, enabled: true}
  - id: gone
    item: fixes
    label: "The old job is gone"
    path: /etc/cron.d/old
    absent: true
  - id: who
    item: fixes
    label: "Ana is in finance"
    user: {name: ana, groups: [finance], locked: false}
`

func TestParseValid(t *testing.T) {
	f, err := checks.Parse("checks.yaml", []byte(valid), []string{"fixes"})
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Checks) != 6 || len(f.Watch) != 2 || len(f.Checks[2].Any) != 2 || f.Checks[3].Unit.Name != "nightly-sync.service" {
		t.Errorf("file = %+v", f)
	}
}

func rep(from, to string) string { return strings.Replace(valid, from, to, 1) }

func TestParseErrors(t *testing.T) {
	long := strings.Repeat("a", 256)
	var many strings.Builder
	many.WriteString("checks:\n")
	for i := 0; i < 65; i++ {
		many.WriteString("  - {id: c" + strings.Repeat("x", i%5) + string(rune('a'+i/5)) + ", item: fixes, label: l, path: /etc/a, absent: true}\n")
	}
	one := func(extra string) string {
		return "checks:\n  - id: c\n    item: fixes\n    label: l\n" + extra
	}
	tests := []struct {
		name, yaml, want string
	}{
		{"unknown key names the check", rep("label: \"The nightly", "bogus: 1\n    label: \"The nightly"), `check "nightly-on"`},
		{"unknown key", "checks: []\nnope: 1\n", "nope"},
		{"two documents", valid + "---\nchecks: []\n", "more than one"},
		{"broken second document", valid + "---\nchecks: [\n", "more than one"},
		{"no checks", "checks: []\n", "1 to 64"},
		{"65 checks", many.String(), "1 to 64"},
		{"bad id", rep("id: gone", "id: Gone"), "id"},
		{"dup id", rep("id: gone", "id: who"), "appears twice"},
		{"label with a control character", rep(`label: "The old job is gone"`, `label: "The old\u001b[31m job"`), "label"},
		{"item not machine", rep("item: fixes\n    label: \"The old", "item: reply\n    label: \"The old"), "not a machine item"},
		{"label empty", rep(`label: "The old job is gone"`, `label: ""`), "label"},
		{"label multiline", rep(`label: "The old job is gone"`, `label: "a\nb"`), "label"},
		{"no assertion", one("    path: /etc/a\n"), "exactly one"},
		{"two assertions", one("    path: /etc/a\n    absent: true\n    is: {type: file}\n"), "exactly one"},
		{"path missing", one("    absent: true\n"), "path"},
		{"outside roots", one("    path: /usr/bin/sudo\n    absent: true\n"), "under one of"},
		{"root prefix only", one("    path: /etcetera\n    absent: true\n"), "under one of"},
		{"hosts", one("    path: /etc/hosts\n    absent: true\n"), "Docker"},
		{"hostname", one("    path: /etc/hostname\n    absent: true\n"), "Docker"},
		{"resolv", one("    path: /etc/resolv.conf\n    absent: true\n"), "Docker"},
		{"dotdot", one("    path: /etc/../etc/a\n    absent: true\n"), "clean"},
		{"double slash", one("    path: /etc//a\n    absent: true\n"), "clean"},
		{"trailing slash", one("    path: /etc/a/\n    absent: true\n"), "clean"},
		{"relative", one("    path: etc/a\n    absent: true\n"), "absolute"},
		{"control", one("    path: \"/etc/a\\u0001\"\n    absent: true\n"), "control"},
		{"too long", one("    path: /etc/" + long + "\n    absent: true\n"), "longer"},
		{"path on user", one("    path: /etc/a\n    user: {name: ana}\n"), "not used"},
		{"absent false", one("    path: /etc/a\n    absent: false\n"), "true"},
		{"is empty", one("    path: /etc/a\n    is: {}\n"), "at least one"},
		{"is type", one("    path: /etc/a\n    is: {type: pipe}\n"), "file, dir or symlink"},
		{"mode unquoted", one("    path: /etc/a\n    is: {mode: 640}\n"), "four octal"},
		{"mode digits", one("    path: /etc/a\n    is: {mode: \"0689\"}\n"), "four octal"},
		{"sizes", one("    path: /etc/a\n    is: {min_size: 5, max_size: 2}\n"), "above max_size"},
		{"owner", one("    path: /etc/a\n    is: {owner: \"a b\"}\n"), "name or a decimal"},
		{"sha256", one("    path: /etc/a\n    is: {sha256: abc}\n"), "64"},
		{"text empty", one("    path: /etc/a\n    text: {}\n"), "at least one"},
		{"regexp bad", one("    path: /etc/a\n    text: {matches: \"(\"}\n"), "RE2"},
		{"regexp long", one("    path: /etc/a\n    text: {matches: \"" + strings.Repeat("a", 201) + "\"}\n"), "longer than 200"},
		{"line trailing space", one("    path: /etc/a\n    text: {has_line: \"x \"}\n"), "trailing"},
		{"dir empty", one("    path: /etc/a\n    dir: {}\n"), "at least one"},
		{"dir bad name", one("    path: /etc/a\n    dir: {has: [a/b]}\n"), "entry name"},
		{"user name", one("    user: {name: \"A b\"}\n"), "user name"},
		{"user gone with fields", one("    user: {name: ana, exists: false, shell: /bin/sh}\n"), "no other field"},
		{"group gone with members", one("    group: {name: lp, exists: false, members: [ana]}\n"), "no other field"},
		{"unit name", one("    unit: {name: a/b.service, enabled: true}\n"), "unit file name"},
		{"unit empty", one("    unit: {name: a.service}\n"), "enabled or masked"},
		{"any one alt", one("    any:\n      - {path: /etc/a, absent: true}\n"), "2 to 4"},
		{"any five alts", one("    any:\n" + strings.Repeat("      - {path: /etc/a, absent: true}\n", 5)), "2 to 4"},
		{"nested any", one("    any:\n      - {path: /etc/a, absent: true}\n      - any: []\n"), "any"},
		{"alt with id", one("    any:\n      - {path: /etc/a, absent: true}\n      - {id: x, path: /etc/b, absent: true}\n"), "id"},
		{"any with two assertions", one("    any:\n      - {path: /etc/a, absent: true, is: {type: file}}\n      - {path: /etc/b, absent: true}\n"), "exactly one"},
		{"any beside path", one("    path: /etc/a\n    any:\n      - {path: /etc/a, absent: true}\n      - {path: /etc/b, absent: true}\n"), "inside each alternative"},
		{"watch outside roots", rep("/srv/shared]", "/usr/bin/x]"), "watch[1]"},
		{"watch hosts", rep("/srv/shared]", "/etc/hosts]"), "Docker"},
		{"watch twice", rep("/srv/shared]", "/etc/cups/printers.conf]"), "appears twice"},
		{"nested watch paths", "watch: [/srv/shared, /srv/shared/a]\n" + one("    path: /etc/a\n    absent: true\n"), "inside watch path"},
		{"watch inside a later one", "watch: [/srv/shared/a/b, /srv/shared]\n" + one("    path: /etc/a\n    absent: true\n"), "inside watch path"},
		{"watch without checks", "watch: [/etc/a]\nchecks: []\n", "1 to 64"},
		{"17 watch paths", "watch: [" + strings.TrimSuffix(strings.Repeat("/etc/a, ", 17), ", ") + "]\n" + one("    path: /etc/a\n    absent: true\n"), "at most 16"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := checks.Parse("exams/r/v/checks/checks.yaml", []byte(tt.yaml), []string{"fixes"})
			if err == nil {
				t.Fatal("accepted")
			}
			if !strings.Contains(err.Error(), tt.want) || !strings.Contains(err.Error(), "checks.yaml") {
				t.Errorf("err = %v, want it to name the file and contain %q", err, tt.want)
			}
		})
	}
}

func TestMachineItemWithoutCheck(t *testing.T) {
	_, err := checks.Parse("c.yaml", []byte(valid), []string{"fixes", "more"})
	if err == nil || !strings.Contains(err.Error(), `machine item "more" has no check`) {
		t.Errorf("err = %v", err)
	}
	if _, err := checks.Parse("c.yaml", []byte(valid), nil); err == nil {
		t.Error("checks for an exam with no machine item were accepted")
	}
}

func TestCheckablePathRoots(t *testing.T) {
	for _, r := range checks.Roots {
		if err := checks.CheckablePath(r + "/x"); err != nil {
			t.Errorf("%s/x: %v", r, err)
		}
	}
	if len(checks.Roots) != 7 {
		t.Errorf("roots = %v", checks.Roots)
	}
}

func TestParseBaseline(t *testing.T) {
	good := `{"/etc/a":{"type":"file","mode":"0644","uid":0,"gid":0,"size":3,"sha256":"` + strings.Repeat("a", 64) + `","lines":["x"]},
"/srv/d":{"type":"dir","mode":"2770","uid":0,"gid":1000,"size":0,"entries":{"f":{"type":"file","mode":"0644","uid":0,"gid":0,"size":1}}}}`
	watch := []string{"/etc/a", "/srv/d"}
	if _, err := checks.ParseBaseline("b.json", []byte(good), watch); err != nil {
		t.Fatal(err)
	}
	if _, err := checks.ParseBaseline("b.json", []byte("{}"), nil); err != nil {
		t.Errorf("empty watch: %v", err)
	}
	tests := []struct{ name, json, want string }{
		{"missing watch path", `{"/etc/a":{"type":"file","mode":"0644"}}`, "no baseline"},
		{"extra path", `{"/etc/b":{"type":"file","mode":"0644"}}`, "not a watch path"},
		{"unknown field", strings.Replace(good, `"size":3`, `"size":3,"x":1`, 1), "unknown field"},
		{"bad type", strings.Replace(good, `"file"`, `"pipe"`, 1), "type"},
		{"bad mode", strings.Replace(good, `"0644","uid":0,"gid":0,"size":3`, `"644","uid":0,"gid":0,"size":3`, 1), "mode"},
		{"nested entries", strings.Replace(good, `"size":1}`, `"size":1,"entries":{"g":{"type":"file","mode":"0644"}}}`, 1), "one level"},
		{"two values", good + good, "more than one"},
		{"too big", `{"x":"` + strings.Repeat("a", checks.MaxBaselineBytes) + `"}`, "larger"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := checks.ParseBaseline("b.json", []byte(tt.json), watch)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("err = %v, want %q", err, tt.want)
			}
		})
	}
}
