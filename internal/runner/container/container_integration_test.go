//go:build integration

package container

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"

	"github.com/kibanyadev/dojo/internal/runner/backend"
	"github.com/kibanyadev/dojo/internal/runner/control"
	"github.com/kibanyadev/dojo/internal/runner/docker"
)

// The backend runs inside the runner, because only a container on a machine's network reaches its SSH and
// only the socket makes the machine. There is no route in the runner to drive it yet (the API calls come
// in PR 9), and production code gets no test-only one, so TestMachineBoots compiles this package's tests
// for the daemon's platform and runs TestInsideRunner in a throwaway container that holds the socket, the
// same way PR 5 reaches the runner with a throwaway curl container. That container carries
// dojo.scope=<project>, so `make test-integration` reaps it, and every machine it makes, with the stack.

const insideEnv = "DOJO_IT_INSIDE"

func sh(t *testing.T, name string, args ...string) string {
	t.Helper()
	out, err := exec.Command(name, args...).CombinedOutput() //nolint:gosec // fixed docker and go CLIs, test only
	if err != nil {
		t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestMachineBoots(t *testing.T) {
	if os.Getenv(insideEnv) != "" {
		t.Skip("runs inside the throwaway runner container")
	}
	runInsideRunner(t, "TestInsideRunner", 10*time.Minute)
}

// runInsideRunner compiles this package's tests for the daemon's platform and runs the named test in a
// throwaway container that holds the socket and carries dojo.scope=<project>. extraScopes name other scopes
// the test makes machines in: they are reaped here too, because `make test-integration` only knows its own.
// The run is bounded by limit; the container is always removed.
func runInsideRunner(t *testing.T, test string, limit time.Duration, extraScopes ...string) string {
	t.Helper()
	proj := os.Getenv("DOJO_COMPOSE_PROJECT")
	if proj == "" {
		t.Fatal("DOJO_COMPOSE_PROJECT is required (make test-integration sets it)")
	}
	arch := map[string]string{"x86_64": "amd64", "aarch64": "arm64"}[sh(t, "docker", "info", "--format", "{{.Architecture}}")]
	if arch == "" {
		t.Fatal("unsupported daemon architecture")
	}
	bin := filepath.Join(t.TempDir(), "container.test")
	build := exec.Command("go", "test", "-c", "-tags", "integration", "-o", bin, ".") //nolint:gosec // fixed go CLI, test only
	build.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+arch, "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the test binary: %v\n%s", err, out)
	}
	sock := os.Getenv("DOCKER_SOCKET")
	if sock == "" {
		sock = "/var/run/docker.sock"
	}
	name := proj + "-it-container-" + uuid.NewString()[:8]
	sh(t, "docker", "create", "--name", name, "--label", "dojo.scope="+proj, "--entrypoint", "/container.test",
		"-e", insideEnv+"=1", "-e", "DOJO_SCOPE="+proj, "-e", "DOJO_COMPOSE_PROJECT="+proj, "-v", sock+":/var/run/docker.sock", "dojo-lab:local",
		"-test.run", "^"+test+"$", "-test.v", "-test.count=1", "-test.timeout="+(limit-2*time.Minute).String())
	t.Cleanup(func() {
		_ = exec.Command("docker", "rm", "-f", name).Run() //nolint:gosec // test cleanup of our own container
		for _, sc := range extraScopes {
			reapScope(sc)
		}
	})
	sh(t, "docker", "cp", bin, name+":/container.test")
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	out, err := exec.CommandContext(ctx, "docker", "start", "-a", name).CombinedOutput() //nolint:gosec // our own container
	t.Logf("inside the runner container:\n%s", out)
	if err != nil || !strings.Contains(string(out), "--- PASS: "+test+" ") {
		t.Fatalf("%s did not pass inside the runner container: %v", test, err)
	}
	return string(out)
}

// reapScope removes the containers, networks and volumes that carry dojo.scope=scope, as the Makefile's REAP does.
func reapScope(scope string) {
	lbl := "label=dojo.scope=" + scope
	list := func(args ...string) []string {
		out, _ := exec.Command("docker", args...).Output() //nolint:gosec // fixed docker CLI, test cleanup
		return strings.Fields(string(out))
	}
	for _, c := range list("ps", "-aq", "--filter", lbl) {
		_ = exec.Command("docker", "rm", "-f", c).Run() //nolint:gosec // test cleanup of our own scope
	}
	for _, n := range list("network", "ls", "-q", "--filter", lbl) {
		_ = exec.Command("docker", "network", "rm", n).Run() //nolint:gosec // test cleanup of our own scope
	}
	for _, v := range list("volume", "ls", "-q", "--filter", lbl) {
		_ = exec.Command("docker", "volume", "rm", v).Run() //nolint:gosec // test cleanup of our own scope
	}
}

// TestInsideRunner is the real check: boot a machine on the daemon, use it, destroy it, find nothing left.
func TestInsideRunner(t *testing.T) {
	if os.Getenv(insideEnv) == "" {
		t.Skip("runs only inside TestMachineBoots' container")
	}
	scope := os.Getenv("DOJO_SCOPE")
	self, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	seed := make([]byte, control.SeedSize)
	if _, err := rand.Read(seed); err != nil {
		t.Fatal(err)
	}
	dc := docker.New("/var/run/docker.sock")
	be, err := NewDocker(dc, Config{Scope: scope, Image: "dojo-lab:local", Self: self, ControlKey: key, HostSeed: seed})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()

	if err := be.Probe(ctx); err != nil {
		t.Fatalf("startup probe: %v", err)
	}
	id := uuid.New()
	inst := backend.Instance{MachineID: id}
	t.Cleanup(func() { _ = be.Destroy(context.Background(), inst) })
	started := time.Now()
	inst, err = be.Create(ctx, backend.Spec{ID: id, Kind: backend.KindLab})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Logf("machine %s at %s, boot %s", inst.InstanceID[:12], inst.PrivateIP, time.Since(started).Round(time.Millisecond))

	script := `set -e
echo "state=$(systemctl is-system-running)"
echo "cgroup=$(grep -c ' /sys/fs/cgroup rw' /proc/self/mountinfo)"
echo "etc=$(grep -c ' /etc ' /proc/self/mountinfo)"
stat -c '%n %a %u:%g' /usr/local/lib/dojo /usr/local/lib/dojo/host_ed25519 /usr/local/lib/dojo/control.pub /usr/local/lib/dojo/learner.pub`
	res, err := be.Exec(ctx, inst, backend.ExecRequest{Script: []byte(script), Timeout: 15 * time.Second})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("Exec: %+v, %v", res, err)
	}
	out := string(res.Output)
	t.Logf("inside the machine:\n%s", out)
	for _, want := range []string{"cgroup=1", "etc=1", "/usr/local/lib/dojo 755 0:0", "host_ed25519 600 0:0", "control.pub 644 0:0", "learner.pub 644 0:0"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q", want)
		}
	}
	if !strings.Contains(out, "state=running") && !strings.Contains(out, "state=degraded") {
		t.Errorf("systemd state: %q", out)
	}

	// ReadFile's size limit is enforced by its real command: 16 KiB reads, one byte more is an error.
	ctl, err := control.NewClient(key, seed)
	if err != nil {
		t.Fatal(err)
	}
	const learnerPub = "/usr/local/lib/dojo/learner.pub"
	for _, c := range []struct {
		size int
		ok   bool
	}{{control.MaxFileSize, true}, {control.MaxFileSize + 1, false}} {
		fill := "head -c " + strconv.Itoa(c.size) + " /dev/zero | tr '\\0' a > " + learnerPub
		if res, err := be.Exec(ctx, inst, backend.ExecRequest{Script: []byte(fill), Timeout: 15 * time.Second}); err != nil || res.ExitCode != 0 {
			t.Fatalf("fill %d: %+v, %v", c.size, res, err)
		}
		got, err := ctl.ReadFile(ctx, net.JoinHostPort(inst.PrivateIP, "22"), id.String(), learnerPub)
		if (err == nil) != c.ok || (c.ok && len(got) != c.size) {
			t.Errorf("ReadFile of %d bytes = %d bytes, %v; want ok=%v", c.size, len(got), err, c.ok)
		}
	}

	if l, err := be.List(ctx); err != nil || len(l) != 1 || l[0].MachineID != id || l[0].PrivateIP != inst.PrivateIP {
		t.Fatalf("List = %+v, %v", l, err)
	}
	if again, err := be.Create(ctx, backend.Spec{ID: id, Kind: backend.KindLab}); err != nil || again.InstanceID != inst.InstanceID {
		t.Fatalf("second Create = %+v, %v", again, err)
	}

	// An exam machine boots the same way, carries its kind in the label, and List returns it beside the lab
	// (the gateway and /v1/sessions read List, so an exam hidden there would be unreachable, R51).
	exID := uuid.New()
	t.Cleanup(func() { _ = be.Destroy(context.Background(), backend.Instance{MachineID: exID}) })
	ex, err := be.Create(ctx, backend.Spec{ID: exID, Kind: backend.KindExam})
	if err != nil || ex.Kind != backend.KindExam {
		t.Fatalf("Create exam = %+v, %v", ex, err)
	}
	if out := run(ctx, t, be, ex, "echo up"); !strings.Contains(out, "up") {
		t.Errorf("exam machine exec: %q", out)
	}
	both, err := be.List(ctx)
	if err != nil || len(both) != 2 {
		t.Fatalf("List with an exam = %+v, %v", both, err)
	}
	kinds := map[uuid.UUID]string{}
	for _, m := range both {
		kinds[m.MachineID] = m.Kind
	}
	if kinds[id] != backend.KindLab || kinds[exID] != backend.KindExam {
		t.Fatalf("List kinds = %v", kinds)
	}
	if again, err := be.Create(ctx, backend.Spec{ID: exID, Kind: backend.KindExam}); err != nil || again.InstanceID != ex.InstanceID || again.Kind != backend.KindExam {
		t.Fatalf("second Create exam = %+v, %v", again, err)
	}
	if _, err := be.Create(ctx, backend.Spec{ID: exID, Kind: backend.KindLab}); !errors.Is(err, backend.ErrKindMismatch) {
		t.Fatalf("Create lab over a running exam = %v, want ErrKindMismatch", err)
	}
	if err := be.Destroy(ctx, ex); err != nil {
		t.Fatalf("Destroy exam: %v", err)
	}
	if _, err := dc.ContainerInspect(ctx, machineName(exID)); !errors.Is(err, docker.ErrNotFound) {
		t.Errorf("exam container left: %v", err)
	}

	if err := be.Destroy(ctx, inst); err != nil {
		t.Fatalf("Destroy: %v", err)
	}
	if err := be.Destroy(ctx, inst); err != nil {
		t.Fatalf("second Destroy: %v", err)
	}
	name := machineName(id)
	if _, err := dc.ContainerInspect(ctx, name); !errors.Is(err, docker.ErrNotFound) {
		t.Errorf("container left: %v", err)
	}
	nets, err := dc.NetworkList(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range nets {
		if n.Name == name {
			t.Errorf("network %s left", n.Name)
		}
	}
	if vols, err := dc.VolumeList(ctx, "dojo.machine="+id.String()); err != nil || len(vols) != 0 {
		t.Errorf("volumes left: %v, %v", vols, err)
	}
	if l, err := be.List(ctx); err != nil || len(l) != 0 {
		t.Errorf("List after Destroy = %+v, %v", l, err)
	}
	if left, err := dc.ContainerList(ctx, "dojo.machine"); err != nil {
		t.Fatal(err)
	} else {
		for _, c := range left {
			if c.Labels["dojo.scope"] == scope && strings.HasPrefix(strings.TrimPrefix(c.Names[0], "/"), "dojo-m-") {
				t.Errorf("machine container %v left (a probe?)", c.Names)
			}
		}
	}
}
