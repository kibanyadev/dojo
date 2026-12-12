//go:build !windows

package routes

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kibanyadev/dojo/internal/runner/backend"
	"github.com/kibanyadev/dojo/internal/runner/control"
	"github.com/kibanyadev/dojo/internal/runnerapi"
)

// contractClient serves the routes over mTLS with real generated certificates and returns the API's own
// client pointed at them: every route is exercised exactly as PR 13 will call it.
func contractClient(t *testing.T, f *fakeBackend) *runnerapi.Client {
	t.Helper()
	root := t.TempDir()
	o := runnerapi.CertOptions{APIDir: filepath.Join(root, "api"), RunnerDir: filepath.Join(root, "runner"), APIUID: 65532,
		Chown: func(string, int, int) error { return nil }, Now: time.Now()}
	if _, err := runnerapi.Generate(o); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(o.APIDir, 0o700); _ = os.Chmod(o.RunnerDir, 0o700) })
	srvCfg, exp, err := runnerapi.ServerConfig(filepath.Join(o.RunnerDir, "ca.pem"), filepath.Join(o.RunnerDir, "runner.pem"), filepath.Join(o.RunnerDir, "runner-key.pem"))
	if err != nil {
		t.Fatal(err)
	}
	cliCfg, _, err := runnerapi.ClientConfig(filepath.Join(o.APIDir, "ca.pem"), filepath.Join(o.APIDir, "api.pem"), filepath.Join(o.APIDir, "api-key.pem"))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(New(Config{Name: "container", Backend: f, Scope: "dojo-it", CertExpires: exp, GatewayHostKey: "ssh-ed25519 AAAA", Log: quiet}))
	srv.TLS = srvCfg
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.StartTLS()
	t.Cleanup(srv.Close)
	// The client config verifies the name "runner"; the address is the test server's loopback one.
	c, err := runnerapi.NewClient(srv.URL, cliCfg)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestTheAPIClientTalksToEveryRoute(t *testing.T) {
	f := newFake()
	c := contractClient(t, f)
	ctx := context.Background()
	id, learner := uuid.NewString(), uuid.NewString()

	h, err := c.Health(ctx)
	if err != nil || h.Backend != "container" || h.Scope != "dojo-it" || h.CertExpiresAt == nil || h.GatewayHostKey != "ssh-ed25519 AAAA" || !h.CertExpiresAt.After(time.Now().Add(80*24*time.Hour)) {
		t.Fatalf("Health = %+v, %v", h, err)
	}
	if l, err := c.List(ctx); err != nil || len(l) != 0 {
		t.Fatalf("empty List = %v, %v", l, err)
	}
	inst, err := c.Create(ctx, id, runnerapi.KindLab)
	if err != nil || inst.ID != id || inst.InstanceID != "cid-"+id || inst.PrivateIP != "10.213.0.3" || inst.CreatedAt.IsZero() {
		t.Fatalf("Create = %+v, %v", inst, err)
	}
	if again, err := c.Create(ctx, id, runnerapi.KindLab); err != nil || again != inst {
		t.Fatalf("second Create = %+v, %v", again, err)
	}
	if l, err := c.List(ctx); err != nil || len(l) != 1 || l[0].ID != id || l[0].Kind != "lab" || l[0].InstanceID != inst.InstanceID {
		t.Fatalf("List = %+v, %v", l, err)
	}
	if err := c.Assign(ctx, id, runnerapi.Owner{LearnerID: learner, ItemID: "support-l1/perms-03"}); err != nil {
		t.Fatalf("Assign: %v", err)
	}
	f.exec = backend.ExecResult{ExitCode: 7, Output: []byte("out"), Duration: 2 * time.Second}
	res, err := c.Setup(ctx, id, []byte("echo \xff binary\n"))
	if err != nil || res != (runnerapi.ExecResult{ExitCode: 7, Output: "out", DurationMS: 2000}) || string(f.execReq.Script) != "echo \xff binary\n" {
		t.Fatalf("Setup = %+v, %v (script %q)", res, err, f.execReq.Script)
	}
	if err := c.SetKeys(ctx, id, []string{ed25519Key + " me@host"}); err != nil || f.writes[0].data != ed25519Key+"\n" {
		t.Fatalf("SetKeys: %v, %+v", err, f.writes)
	}
	if err := c.SetKeys(ctx, id, nil); err != nil || f.writes[1].data != "" {
		t.Fatalf("SetKeys(nil): %v, %+v", err, f.writes)
	}
	if err := c.Destroy(ctx, id); err != nil {
		t.Fatalf("Destroy: %v", err)
	}
	if err := c.Destroy(ctx, id); err != nil { // nothing left
		t.Fatalf("second Destroy: %v", err)
	}
}

func TestTheAPIClientSeesTheDocumentedErrors(t *testing.T) {
	f := newFake()
	c := contractClient(t, f)
	ctx := context.Background()
	id := uuid.NewString()
	learner := uuid.NewString()
	if _, err := c.Setup(ctx, id, []byte("x")); !errors.Is(err, runnerapi.ErrNotFound) {
		t.Errorf("Setup on nothing = %v", err)
	}
	if err := c.SetKeys(ctx, id, nil); !errors.Is(err, runnerapi.ErrNotFound) {
		t.Errorf("SetKeys on nothing = %v", err)
	}
	if err := c.Assign(ctx, id, runnerapi.Owner{LearnerID: learner, ItemID: "x"}); !errors.Is(err, runnerapi.ErrBadRequest) {
		t.Errorf("Assign bad item = %v", err)
	}
	if err := c.SetKeys(ctx, id, []string{"command=\"x\" " + ed25519Key}); !errors.Is(err, runnerapi.ErrBadRequest) {
		t.Errorf("SetKeys with options = %v", err)
	}
	f.err = errDocker
	err := c.Destroy(ctx, id)
	if !errors.Is(err, runnerapi.ErrBackend) || strings.Contains(err.Error(), "secret") {
		t.Errorf("Destroy on a failing backend = %v", err)
	}
	f.err = control.ErrTimeout
	f.add(uuid.MustParse(id))
	if _, err := c.Setup(ctx, id, []byte("sleep")); !errors.Is(err, runnerapi.ErrTimeout) {
		t.Errorf("Setup timeout = %v", err)
	}
}

func TestTheAPIClientSeesAKindMismatchApartFromFull(t *testing.T) {
	f := newFake()
	c := contractClient(t, f)
	f.err = backend.ErrKindMismatch
	_, err := c.Create(context.Background(), uuid.NewString(), runnerapi.KindExam)
	if !errors.Is(err, runnerapi.ErrKindMismatch) || errors.Is(err, runnerapi.ErrFull) {
		t.Fatalf("Create = %v, want ErrKindMismatch only", err)
	}
}

func TestTheAPIClientTalksToTheDiskRoutes(t *testing.T) {
	f := newFake()
	c := contractClient(t, f)
	ctx := context.Background()
	id := uuid.New()
	f.addKind(id, backend.KindExam)
	d, err := c.Detach(ctx, id.String())
	if err != nil || d.ID != id.String() || d.DetachedAt.IsZero() {
		t.Fatalf("Detach = %+v, %v", d, err)
	}
	lab := uuid.NewString()
	f.add(uuid.MustParse(lab))
	if _, err := c.Detach(ctx, lab); !errors.Is(err, runnerapi.ErrKindMismatch) {
		t.Errorf("Detach of a lab = %v", err)
	}
	if _, err := c.Detach(ctx, uuid.NewString()); !errors.Is(err, runnerapi.ErrNotFound) {
		t.Errorf("Detach of nothing = %v", err)
	}
	f.checkRes = backend.CheckResult{Output: []byte(`{"version":1,"results":[]}`)}
	out, err := c.CheckDisk(ctx, id.String(), []byte(validCheck))
	if err != nil || string(out) != `{"version":1,"results":[]}` || string(f.checkReq.Spec) != validCheck {
		t.Fatalf("CheckDisk = %s, %v", out, err)
	}
	if _, err := c.CheckDisk(ctx, id.String(), []byte(`{"version":1}`)); !errors.Is(err, runnerapi.ErrBadRequest) {
		t.Errorf("CheckDisk of an invalid request = %v", err)
	}
	f.errs["check"] = backend.ErrNotFound
	if _, err := c.CheckDisk(ctx, id.String(), []byte(validCheck)); !errors.Is(err, runnerapi.ErrNotFound) {
		t.Errorf("CheckDisk of nothing = %v", err)
	}
	f.disks = []backend.Disk{{ID: id.String(), DetachedAt: time.Now()}}
	if l, err := c.ListDisks(ctx); err != nil || len(l) != 1 || l[0].ID != id.String() {
		t.Fatalf("ListDisks = %+v, %v", l, err)
	}
	if err := c.DeleteDisk(ctx, id.String()); err != nil || f.deleted[0] != id.String() {
		t.Fatalf("DeleteDisk: %v %v", err, f.deleted)
	}
	f.errs["deletedisk"] = backend.ErrInUse
	if err := c.DeleteDisk(ctx, id.String()); !errors.Is(err, runnerapi.ErrInUse) || errors.Is(err, runnerapi.ErrFull) {
		t.Errorf("DeleteDisk in use = %v", err)
	}
}
