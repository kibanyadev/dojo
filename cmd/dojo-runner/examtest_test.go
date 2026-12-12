package main

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/kibanyadev/dojo/internal/exam/checks"
	"github.com/kibanyadev/dojo/internal/runner/backend"
)

const testChecks = `watch: [/etc/x/p.conf]
checks:
  - id: ready
    item: fixes
    label: "ready"
    path: /etc/x/p.conf
    text: {has_line: "queue=ready"}
  - id: perms
    item: fixes
    label: "perms"
    path: /etc/x/p.conf
    is: {type: file, mode: "0644"}
`

var testBase = checks.Baseline{"/etc/x/p.conf": {Type: "file", Mode: "0644", Size: 12, SHA256: strings.Repeat("a", 64), Lines: []string{"queue=stuck"}}}

// fakeBE records machines and answers CheckDisk from the script that ran on the machine.
type fakeBE struct {
	backend.Backend
	mu        sync.Mutex
	scripts   map[string]string
	destroyed int
	deleted   int
	checkErr  error
	// answer maps the script that ran to the ids that fail and whether the diff names a change.
	failing map[string][]string
	changed map[string]bool
}

func (f *fakeBE) Create(_ context.Context, s backend.Spec) (backend.Instance, error) {
	return backend.Instance{MachineID: s.ID}, nil
}

func (f *fakeBE) Exec(_ context.Context, i backend.Instance, r backend.ExecRequest) (backend.ExecResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.scripts[i.MachineID.String()] = string(r.Script)
	return backend.ExecResult{}, nil
}
func (f *fakeBE) Stop(context.Context, backend.Instance) error { return nil }
func (f *fakeBE) DetachDisk(_ context.Context, i backend.Instance) (backend.Disk, error) {
	return backend.Disk{ID: i.MachineID.String()}, nil
}
func (f *fakeBE) Destroy(context.Context, backend.Instance) error { f.destroyed++; return nil }
func (f *fakeBE) DeleteDisk(context.Context, backend.Disk) error  { f.deleted++; return nil }

func (f *fakeBE) CheckDisk(_ context.Context, d backend.Disk, r backend.CheckRequest) (backend.CheckResult, error) {
	if f.checkErr != nil {
		return backend.CheckResult{}, f.checkErr
	}
	req, err := checks.ParseRequest(r.Spec)
	if err != nil {
		return backend.CheckResult{}, err
	}
	script := f.scripts[d.ID]
	ans := checks.Answer{Version: 1, Results: []checks.Result{}, Changes: []checks.Change{}}
	for _, c := range req.Checks {
		res := checks.Result{ID: c.ID, Passed: true, Reason: "ok"}
		for _, id := range f.failing[script] {
			if id == c.ID {
				res = checks.Result{ID: c.ID, Reason: "wrong_content"}
			}
		}
		ans.Results = append(ans.Results, res)
	}
	if f.changed[script] {
		ans.Changes = append(ans.Changes, checks.Change{Path: "/etc/x/p.conf", Kind: "changed", From: 1, To: 1})
	}
	raw, _ := json.Marshal(ans)
	return backend.CheckResult{Output: raw}, nil
}

func newFake() *fakeBE {
	return &fakeBE{scripts: map[string]string{}, failing: map[string][]string{
		"setup": {"ready"}, "wrong": {"ready"},
	}, changed: map[string]bool{"fix": true, "wrong": true}}
}

// scriptBE returns scripts by name: the fake keys its answers on the last script a machine ran.
func testVariant() *variant {
	f, err := checks.Parse("c.yaml", []byte(testChecks), []string{"fixes"})
	if err != nil {
		panic(err)
	}
	return &variant{file: f, setup: []byte("setup"), baseline: testBase, solution: []byte("fix"), wrong: map[string][]byte{"wrong-a.sh": []byte("wrong")}}
}

func newHarness(f *fakeBE, base checks.Baseline) (*harness, *strings.Builder) {
	var out strings.Builder
	return &harness{be: f, out: &out, snap: func(context.Context, backend.Instance, []string) (checks.Baseline, error) { return base, nil }}, &out
}

func TestHarnessRun(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*fakeBE)
		base    checks.Baseline
		wantErr string
	}{
		{"all good", func(*fakeBE) {}, testBase, ""},
		{"solution fails a check", func(f *fakeBE) { f.failing["fix"] = []string{"perms"} }, testBase, "solution.sh: every check must pass, failed: [perms (wrong_content)]"},
		{"wrong fix passes", func(f *fakeBE) { delete(f.failing, "wrong") }, testBase, "wrong-a.sh: at least one check must fail"},
		{"unfixed state passes", func(f *fakeBE) { delete(f.failing, "setup") }, testBase, "setup only: at least one check must fail"},
		{"solution changes nothing", func(f *fakeBE) { f.changed["fix"] = false }, testBase, "solution.sh: the diff against the baseline is wrong"},
		{"setup differs from baseline", func(*fakeBE) {}, checks.Baseline{"/etc/x/p.conf": {Type: "file", Mode: "0600", Size: 12}}, "the post-setup state differs from the baseline"},
		{"checker fails", func(f *fakeBE) { f.checkErr = errors.New("checker down") }, testBase, "checker down"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFake()
			f.scripts = map[string]string{}
			tt.mutate(f)
			h, out := newHarness(f, tt.base)
			err := h.run(context.Background(), testVariant(), filepath.Join(t.TempDir(), "baseline.json"), false)
			if tt.wantErr == "" && err != nil || tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("err = %v, want %q\n%s", err, tt.wantErr, out)
			}
			if f.destroyed != 3 || f.deleted != 3 {
				t.Errorf("destroyed %d, deleted %d machines' disks, want 3 each", f.destroyed, f.deleted)
			}
		})
	}
}

func TestHarnessWriteBaseline(t *testing.T) {
	path := filepath.Join(t.TempDir(), "baseline.json")
	f := newFake()
	h, out := newHarness(f, testBase)
	v := testVariant()
	v.baseline = checks.Baseline{"/etc/x/p.conf": {Type: "file", Mode: "0600"}}
	if err := h.run(context.Background(), v, path, true); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := checks.ParseBaseline("baseline.json", raw, v.file.Watch); err != nil {
		t.Fatalf("written baseline does not parse: %v", err)
	}
	if !strings.HasSuffix(string(raw), "}\n") || !strings.Contains(string(raw), `"mode": "0644"`) || !strings.Contains(out.String(), "wrote") {
		t.Errorf("baseline %s, output %s", raw, out)
	}
	f2 := newFake()
	h2, out2 := newHarness(f2, testBase)
	if err := h2.run(context.Background(), v, path, true); err != nil || !strings.Contains(out2.String(), "unchanged") {
		t.Errorf("second write: %v %s", err, out2)
	}
}

func TestHarnessWriteSkippedOnFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "baseline.json")
	f := newFake()
	delete(f.failing, "wrong")
	h, _ := newHarness(f, testBase)
	if err := h.run(context.Background(), testVariant(), path, true); err == nil {
		t.Fatal("want an error")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("baseline written after a failed run: %v", err)
	}
}

func hexName(s string) string { return "x" + hex.EncodeToString([]byte(s)) }

func TestParseSnapshot(t *testing.T) {
	sha := strings.Repeat("b", 64)
	out := "BEGIN\nd 755 0 0 4096 - x\nf 644 0 0 12 " + sha + " " + hexName("a b") + "\nl 777 0 0 5 " + sha + " " + hexName("lnk") + "\nEND\n"
	self, entries, err := parseSnapshot(out)
	if err != nil {
		t.Fatal(err)
	}
	if self.Type != "dir" || self.Mode != "0755" || self.Size != 0 || len(entries) != 2 {
		t.Fatalf("self %+v entries %+v", self, entries)
	}
	if e := entries["a b"]; e.Type != "file" || e.Mode != "0644" || e.Size != 12 || e.SHA256 != sha {
		t.Errorf("file entry %+v", e)
	}
	if e := entries["lnk"]; e.Type != "symlink" || e.Mode != "0777" {
		t.Errorf("symlink entry %+v", e)
	}
	for name, bad := range map[string]string{
		"cut":      "d 755 0 0 4096 - x\nEND\n",
		"no self":  "BEGIN\nf 644 0 0 1 " + sha + " " + hexName("a") + "\nEND\n",
		"socket":   "BEGIN\ns 644 0 0 1 - x\nEND\n",
		"bad mode": "BEGIN\nf 9 0 0 1 - x\nEND\n",
		"noise":    "BEGIN\nsha256sum: nope\nEND\n",
	} {
		if _, _, err := parseSnapshot(bad); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

// linesBE serves a file's chunks through the fake exec: tail -c +N | head -c M | base64.
type linesBE struct {
	backend.Backend
	body []byte
	exit int
}

func (l linesBE) Exec(_ context.Context, _ backend.Instance, r backend.ExecRequest) (backend.ExecResult, error) {
	var off, n int
	if _, err := fmt.Sscanf(strings.SplitN(string(r.Script), "tail -c +", 2)[1], "%d", &off); err != nil {
		return backend.ExecResult{}, err
	}
	n = chunkBytes
	end := min(off-1+n, len(l.body))
	return backend.ExecResult{ExitCode: l.exit, Output: []byte(base64.StdEncoding.EncodeToString(l.body[off-1 : end]))}, nil
}

func TestFillLines(t *testing.T) {
	big := strings.Repeat("0123456789\n", 2000) // 22,000 bytes, three chunks
	tests := []struct {
		name  string
		body  string
		size  int64
		typ   string
		exit  int
		want  int
		isErr bool
	}{
		{"text", "a\nb\n", 4, "file", 0, 2, false},
		{"no final newline", "a\nb", 3, "file", 0, 2, false},
		{"three chunks", big, int64(len(big)), "file", 0, 2000, false},
		{"binary", "a\x00b\n", 4, "file", 0, 0, false},
		{"empty", "", 0, "file", 0, 0, false},
		{"over 64 KiB", "x", maxLineBytes + 1, "file", 0, 0, false},
		{"directory", "", 4, "dir", 0, 0, false},
		{"read fails", "a\n", 2, "file", 1, 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := &harness{be: linesBE{body: []byte(tt.body), exit: tt.exit}}
			e := checks.Entry{Type: tt.typ, Size: tt.size}
			err := h.fillLines(context.Background(), backend.Instance{}, "/etc/x", &e)
			if (err != nil) != tt.isErr || len(e.Lines) != tt.want {
				t.Fatalf("lines %d, err %v; want %d, err %v", len(e.Lines), err, tt.want, tt.isErr)
			}
		})
	}
}

func TestLoadVariant(t *testing.T) {
	write := func(t *testing.T, files map[string]string) string {
		dir := t.TempDir()
		for n, c := range files {
			p := filepath.Join(dir, n)
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(c), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}
	full := map[string]string{"setup.sh": "s", "solution.sh": "f", "wrong-a.sh": "w", "checks/checks.yaml": testChecks}
	without := func(k string) map[string]string {
		m := map[string]string{}
		for n, c := range full {
			if n != k {
				m[n] = c
			}
		}
		return m
	}
	v, err := loadVariant(write(t, full))
	if err != nil || v.baseline != nil || len(v.wrong) != 1 || string(v.solution) != "f" {
		t.Fatalf("%+v, %v", v, err)
	}
	for _, k := range []string{"setup.sh", "solution.sh", "wrong-a.sh", "checks/checks.yaml"} {
		if _, err := loadVariant(write(t, without(k))); err == nil {
			t.Errorf("no error without %s", k)
		}
	}
	bad := map[string]string{"checks/baseline.json": `{"/etc/other": {"type":"file","mode":"0644"}}`}
	for n, c := range full {
		bad[n] = c
	}
	if _, err := loadVariant(write(t, bad)); err == nil {
		t.Error("a baseline for the wrong path was accepted")
	}
}

func TestExamTestArgs(t *testing.T) {
	good := map[string]string{"DOJO_ENV": "local", "DOJO_SCOPE": "x"}
	tests := []struct {
		name string
		args []string
		env  map[string]string
		want string
	}{
		{"no variant", nil, good, "usage"},
		{"extra arg", []string{"-variant", "d", "x"}, good, "usage"},
		{"not local", []string{"-variant", "d"}, map[string]string{"DOJO_ENV": "pro", "DOJO_SCOPE": "x"}, "DOJO_ENV=local"},
		{"missing dir", []string{"-variant", filepath.Join(t.TempDir(), "none")}, good, "setup.sh"}, // the OS error text differs on Windows,
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := examTest(tt.args, env(tt.env), &strings.Builder{})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want %q", err, tt.want)
			}
		})
	}
}
