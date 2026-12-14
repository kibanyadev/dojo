package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// The binary never executes or loads anything, and reads the disk only through its in-root resolver
// (R75). These two tests are a lint, not a proof.

var forbiddenImports = []string{"os/exec", "net", "plugin", "os/user"}

var forbiddenCalls = map[string][]string{
	"os": {"StartProcess", "Open", "OpenFile", "Create", "Stat", "Lstat", "ReadFile", "ReadDir", "Readlink",
		"DirFS", "OpenRoot", "OpenInRoot", "Chdir"},
	"syscall": {"ForkExec", "StartProcess", "Exec", "Open", "Stat", "Lstat", "Readlink",
		"Syscall", "Syscall6", "RawSyscall", "RawSyscall6"},
	"golang.org/x/sys/unix": {"Exec", "Stat", "Lstat", "Readlink", "Chdir",
		"Syscall", "Syscall6", "RawSyscall", "RawSyscall6"},
	"path/filepath": {"Walk", "WalkDir", "EvalSymlinks", "Glob"},
	"io/ioutil":     {"ReadFile", "ReadDir"},
}

// ownSources lists the files of every package of this module under cmd/dojo-check and internal/exam that the
// Linux binary links, so a package added later is scanned without editing a list.
func ownSources(t *testing.T) map[string][]string {
	t.Helper()
	cmd := exec.Command("go", "list", "-deps", "-f", "{{.ImportPath}}|{{.Dir}}|{{join .GoFiles \",\"}}", ".")
	cmd.Env = append(os.Environ(), "GOOS=linux", "CGO_ENABLED=0")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	mod, err := exec.Command("go", "list", "-m").Output()
	if err != nil {
		t.Fatalf("go list -m: %v", err)
	}
	m := strings.TrimSpace(string(mod))
	pkgs := map[string][]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		f := strings.SplitN(line, "|", 3)
		if len(f) != 3 {
			continue
		}
		if !strings.HasPrefix(f[0], m+"/cmd/dojo-check") && !strings.HasPrefix(f[0], m+"/internal/exam") {
			continue
		}
		for _, name := range strings.Split(f[2], ",") {
			if name != "" {
				pkgs[f[0]] = append(pkgs[f[0]], filepath.Join(f[1], name))
			}
		}
	}
	return pkgs
}

func TestSourceLint(t *testing.T) {
	pkgs := ownSources(t)
	files := 0
	for _, want := range []string{"/cmd/dojo-check", "/cmd/dojo-check/internal/drop", "/internal/exam/checks"} {
		found := false
		for p := range pkgs {
			found = found || strings.HasSuffix(p, want)
		}
		if !found {
			t.Fatalf("package %s is not scanned: %v", want, pkgs)
		}
	}
	for _, names := range pkgs {
		for _, path := range names {
			src, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			for _, v := range lintSource(t, path, src) {
				t.Error(v)
			}
			files++
		}
	}
	if files < 8 {
		t.Fatalf("scanned %d files: the package list is wrong", files)
	}
}

func TestSourceLintCatches(t *testing.T) {
	src := `package x
import (
	"os"
	sys "golang.org/x/sys/unix"
	"path/filepath"
	"net/http"
	run "os/exec"
	. "syscall"
)
func f() { os.ReadFile("/x"); sys.Exec("", nil, nil); sys.RawSyscall(0, 0, 0, 0); Syscall(0, 0, 0, 0); filepath.WalkDir(".", nil); run.Command("x"); _ = http.Get }
`
	got := lintSource(t, "x.go", []byte(src))
	for _, want := range []string{"net/http", "os/exec", "os.ReadFile", "unix.Exec", "unix.RawSyscall", "filepath.WalkDir", "dot import"} {
		found := false
		for _, v := range got {
			found = found || strings.Contains(v, want)
		}
		if !found {
			t.Errorf("missed %s in %q", want, got)
		}
	}
}

func lintSource(t *testing.T, name string, src []byte) []string {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), name, src, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	names := map[string]string{}
	for _, imp := range f.Imports {
		p, _ := strconv.Unquote(imp.Path.Value)
		if imp.Name != nil && imp.Name.Name == "." {
			out = append(out, name+": dot import of "+p)
		}
		for _, bad := range forbiddenImports {
			if p == bad || strings.HasPrefix(p, bad+"/") {
				out = append(out, name+": imports "+p)
			}
		}
		local := p[strings.LastIndex(p, "/")+1:]
		if imp.Name != nil {
			local = imp.Name.Name
		}
		names[local] = p
	}
	ast.Inspect(f, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		id, ok := sel.X.(*ast.Ident)
		if !ok {
			return true
		}
		p, ok := names[id.Name]
		if !ok {
			return true
		}
		for _, bad := range forbiddenCalls[p] {
			if sel.Sel.Name == bad {
				out = append(out, name+": uses "+p[strings.LastIndex(p, "/")+1:]+"."+bad)
			}
		}
		return true
	})
	return out
}

// TestLinkedSymbols builds the Linux binary as shipped and fails if a process or plugin entry point is linked.
func TestLinkedSymbols(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the binary")
	}
	bin := filepath.Join(t.TempDir(), "dojo-check")
	build := exec.Command("go", "build", "-trimpath", "-o", bin, ".")
	build.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+runtime.GOARCH, "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	out, err := exec.Command("go", "tool", "nm", bin).Output()
	if err != nil {
		t.Fatalf("nm: %v", err)
	}
	syms := map[string]bool{}
	for _, line := range strings.Split(string(out), "\n") {
		if f := strings.Fields(line); len(f) >= 3 {
			syms[f[len(f)-1]] = true
		}
	}
	for _, must := range []string{"main.main", "golang.org/x/sys/unix.openat2", "github.com/kibanyadev/dojo/cmd/dojo-check/internal/drop.Drop"} {
		if !syms[must] {
			t.Fatalf("%s is not in the symbol table: the nm parse is wrong", must)
		}
	}
	for s := range syms {
		for _, bad := range []string{"os.StartProcess", "syscall.forkExec", "syscall.Exec", "plugin.Open", "os/exec."} {
			if s == bad || (strings.HasSuffix(bad, ".") && strings.HasPrefix(s, bad)) {
				t.Errorf("%s is linked", s)
			}
		}
	}
}
