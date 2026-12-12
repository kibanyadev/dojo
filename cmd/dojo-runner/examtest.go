package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"syscall"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"
	"gopkg.in/yaml.v3"

	"github.com/kibanyadev/dojo/internal/exam/checks"
	"github.com/kibanyadev/dojo/internal/runner/backend"
	"github.com/kibanyadev/dojo/internal/runner/container"
	"github.com/kibanyadev/dojo/internal/runner/control"
	"github.com/kibanyadev/dojo/internal/runner/docker"
)

const (
	examTestUsage = "usage: dojo-runner exam-test -variant DIR [-write-baseline]"
	examTestLimit = 15 * time.Minute
	scriptTimeout = 2 * time.Minute
	chunkBytes    = 8192 // base64 of this fits the 16 KiB exec tail
	maxLineBytes  = 64 << 10
)

// harness runs a variant's scripts on fresh machines of a backend (R90).
type harness struct {
	be   backend.Backend
	snap func(ctx context.Context, inst backend.Instance, watch []string) (checks.Baseline, error)
	out  io.Writer
}

// variant is a variant directory as the harness reads it.
type variant struct {
	file     *checks.File
	setup    []byte
	baseline checks.Baseline // nil when baseline.json is absent
	solution []byte
	wrong    map[string][]byte
}

func examTest(args []string, getenv func(string) string, out io.Writer) error {
	fs := flag.NewFlagSet("exam-test", flag.ContinueOnError)
	dir := fs.String("variant", "", "the variant directory")
	write := fs.Bool("write-baseline", false, "write checks/baseline.json instead of comparing")
	if err := fs.Parse(args); err != nil || *dir == "" || fs.NArg() != 0 {
		return errors.New(examTestUsage)
	}
	cfg, err := loadConfig(getenv)
	if err != nil {
		return err
	}
	v, err := loadVariant(*dir)
	if err != nil {
		return err
	}
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	key, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		return err
	}
	seed := make([]byte, control.SeedSize)
	if _, err := rand.Read(seed); err != nil {
		return err
	}
	self, err := os.Hostname()
	if err != nil {
		return err
	}
	be, err := container.NewDocker(docker.New(cfg.Socket), container.Config{Scope: cfg.Scope, Image: cfg.LabImage, Self: self, ControlKey: key, HostSeed: seed})
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, examTestLimit)
	defer cancel()
	if err := be.Probe(ctx); err != nil {
		return err
	}
	h := &harness{be: be, out: out}
	h.snap = h.snapshot
	return h.run(ctx, v, filepath.Join(*dir, "checks", checks.BaselineName), *write)
}

func loadVariant(dir string) (*variant, error) {
	read := func(parts ...string) ([]byte, error) {
		return os.ReadFile(filepath.Join(append([]string{dir}, parts...)...))
	}
	v := &variant{wrong: map[string][]byte{}}
	var err error
	if v.setup, err = read("setup.sh"); err != nil {
		return nil, err
	}
	if v.solution, err = read("solution.sh"); err != nil {
		return nil, err
	}
	raw, err := read("checks", checks.FileName)
	if err != nil {
		return nil, err
	}
	var items struct{ Checks []struct{ Item string } }
	if err := yaml.Unmarshal(raw, &items); err != nil {
		return nil, fmt.Errorf("%s: %w", checks.FileName, err)
	}
	var machine []string
	for _, c := range items.Checks {
		machine = append(machine, c.Item)
	}
	if v.file, err = checks.Parse(checks.FileName, raw, machine); err != nil {
		return nil, err
	}
	if raw, err = read("checks", checks.BaselineName); err == nil {
		if v.baseline, err = checks.ParseBaseline(checks.BaselineName, raw, v.file.Watch); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	names, err := filepath.Glob(filepath.Join(dir, "wrong-*.sh"))
	if err != nil {
		return nil, err
	}
	for _, n := range names {
		if v.wrong[filepath.Base(n)], err = os.ReadFile(n); err != nil { //nolint:gosec // a variant directory the operator named
			return nil, err
		}
	}
	if len(v.wrong) == 0 {
		return nil, errors.New("the variant needs at least one wrong-*.sh")
	}
	return v, nil
}

// scenario is one fresh machine: setup, the baseline, an optional fix, then the checker on its disk.
type scenario struct {
	name   string
	script []byte
	pass   bool   // every check must pass; otherwise at least one must fail
	diff   string // "none": the diff must be empty; "some": it must name a change; "": either
}

func (h *harness) run(ctx context.Context, v *variant, baselinePath string, write bool) error {
	scs := []scenario{{name: "setup only", diff: "none"}, {name: "solution.sh", script: v.solution, pass: true, diff: "some"}}
	var names []string
	for n := range v.wrong {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		scs = append(scs, scenario{name: n, script: v.wrong[n]})
	}
	ref := v.baseline
	if write {
		ref = nil
	}
	var errs []error
	for _, sc := range scs {
		if err := h.scenario(ctx, v, sc, &ref); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", sc.name, err))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	if write {
		return h.writeBaseline(baselinePath, ref)
	}
	_, _ = fmt.Fprintf(h.out, "exam-test ok: %d scenarios, baseline matches %s\n", len(scs), baselinePath)
	return nil
}

func (h *harness) scenario(ctx context.Context, v *variant, sc scenario, ref *checks.Baseline) (err error) {
	id := uuid.New()
	inst := backend.Instance{MachineID: id}
	defer func() {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer cancel()
		err = errors.Join(err, h.be.Destroy(cctx, inst), h.be.DeleteDisk(cctx, backend.Disk{ID: id.String()}))
	}()
	if inst, err = h.be.Create(ctx, backend.Spec{ID: id, Kind: backend.KindExam}); err != nil {
		return err
	}
	if err := h.exec(ctx, inst, "setup.sh", v.setup); err != nil {
		return err
	}
	base, err := h.snap(ctx, inst, v.file.Watch)
	if err != nil {
		return err
	}
	if *ref == nil {
		*ref = base
	} else if a, b := mustJSON(*ref), mustJSON(base); !bytes.Equal(a, b) {
		return fmt.Errorf("the post-setup state differs from the baseline:\nbaseline:\n%s\nnow:\n%s", a, b)
	}
	if sc.script != nil {
		if err := h.exec(ctx, inst, sc.name, sc.script); err != nil {
			return err
		}
	}
	if err := h.be.Stop(ctx, inst); err != nil {
		return err
	}
	disk, err := h.be.DetachDisk(ctx, inst)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(checks.Request{Version: checks.Version, Checks: v.file.Checks, Watch: v.file.Watch, Baseline: *ref})
	if err != nil {
		return err
	}
	req, err := checks.ParseRequest(raw)
	if err != nil {
		return err
	}
	res, err := h.be.CheckDisk(ctx, disk, backend.CheckRequest{Spec: raw})
	if err != nil {
		return err
	}
	ans, err := checks.ParseAnswer(res.Output, req)
	if err != nil {
		return err
	}
	var failed []string
	for _, r := range ans.Results {
		if !r.Passed {
			failed = append(failed, r.ID+" ("+r.Reason+")")
		}
	}
	var changes []string
	for _, c := range ans.Changes {
		changes = append(changes, c.Kind+" "+c.Path)
	}
	_, _ = fmt.Fprintf(h.out, "%-14s %d/%d checks pass, failed: %v, changes: %v\n", sc.name, len(ans.Results)-len(failed), len(ans.Results), failed, changes)
	switch {
	case sc.pass && len(failed) > 0:
		return fmt.Errorf("every check must pass, failed: %v", failed)
	case !sc.pass && len(failed) == 0:
		return errors.New("at least one check must fail, none did")
	case sc.diff == "some" && len(changes) == 0, sc.diff == "none" && len(changes) > 0:
		return fmt.Errorf("the diff against the baseline is wrong: %v", changes)
	}
	return nil
}

func (h *harness) exec(ctx context.Context, inst backend.Instance, name string, script []byte) error {
	res, err := h.be.Exec(ctx, inst, backend.ExecRequest{Script: script, Timeout: scriptTimeout})
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("%s exited %d: %s", name, res.ExitCode, res.Output)
	}
	return nil
}

func (h *harness) writeBaseline(path string, b checks.Baseline) error {
	data := append(mustJSON(b), '\n')
	old, err := os.ReadFile(path) //nolint:gosec // the variant's own baseline
	switch {
	case err == nil && bytes.Equal(old, data):
		_, _ = fmt.Fprintf(h.out, "exam-test ok: %s is unchanged\n", path)
		return nil
	case err != nil && !errors.Is(err, os.ErrNotExist):
		return err
	}
	if err := os.WriteFile(path, data, 0o644); err != nil { //nolint:gosec // content, not a secret
		return err
	}
	_, _ = fmt.Fprintf(h.out, "exam-test ok: wrote %s\n", path)
	return nil
}

func mustJSON(v any) []byte {
	b, _ := json.MarshalIndent(v, "", "  ")
	return b
}
