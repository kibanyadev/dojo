//go:build integration

package container

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"net"
	"net/netip"
	"os"
	"regexp"
	"slices"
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

// What a lab machine can and cannot do (technical design 3.11: R11, R14, R18, R21 and the spike). Like
// TestMachineBoots, the checks run inside a throwaway runner container, because only it holds the socket and
// joins the machine networks. Everything the machines are asked is asked over the control SSH.

const otherScopeSuffix = "-pr8-other"

func TestIsolation(t *testing.T) {
	if os.Getenv(insideEnv) != "" {
		t.Skip("runs inside the throwaway runner container")
	}
	proj := os.Getenv("DOJO_COMPOSE_PROJECT")
	if proj == "" {
		t.Fatal("DOJO_COMPOSE_PROJECT is required (make test-integration sets it)")
	}
	runInsideRunner(t, "TestIsolationInsideRunner", 12*time.Minute, proj+otherScopeSuffix)
}

// capMask is the twelve capabilities of R18 by number (linux/capability.h): CHOWN, DAC_OVERRIDE, FOWNER,
// FSETID, KILL, SETGID, SETUID, SETPCAP, NET_BIND_SERVICE, SYS_CHROOT, AUDIT_WRITE, SETFCAP.
func capMask() uint64 {
	var m uint64
	for _, c := range []uint{0, 1, 3, 4, 5, 6, 7, 8, 10, 18, 29, 31} {
		m |= 1 << c
	}
	return m
}

func newIsoBackend(t *testing.T, dc *docker.Client, scope, self string, key ssh.Signer, seed []byte) *Backend {
	t.Helper()
	be, err := NewDocker(dc, Config{Scope: scope, Image: "dojo-lab:local", Self: self, ControlKey: key, HostSeed: seed})
	if err != nil {
		t.Fatal(err)
	}
	return be
}

// run executes a script on a machine and returns its output; the exit code must be 0 (scripts end with an echo).
func run(ctx context.Context, t *testing.T, be *Backend, inst backend.Instance, script string) string {
	t.Helper()
	res, err := be.Exec(ctx, inst, backend.ExecRequest{Script: []byte(script), Timeout: 30 * time.Second})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("Exec %q: %+v, %v", script, res, err)
	}
	return string(res.Output)
}

// reach asks the machine to open a TCP connection; it reports whether it connected and the probe's exit code
// (124 = timed out, 1 = refused or no route).
func reach(ctx context.Context, t *testing.T, be *Backend, inst backend.Instance, ip string, port int) (bool, int) {
	t.Helper()
	if _, err := netip.ParseAddr(ip); err != nil {
		t.Fatalf("not an address: %q", ip)
	}
	out := run(ctx, t, be, inst, fmt.Sprintf("timeout 4 bash -c 'exec 3<>/dev/tcp/%s/%d' 2>/dev/null; echo rc=$?", ip, port))
	m := regexp.MustCompile(`rc=(\d+)`).FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("no rc in %q", out)
	}
	rc, _ := strconv.Atoi(m[1])
	return rc == 0, rc
}

// serviceIPs returns the addresses of a compose service's container on every network it joins.
func serviceIPs(ctx context.Context, t *testing.T, dc *docker.Client, project, service string) []string {
	t.Helper()
	l, err := dc.ContainerList(ctx, "com.docker.compose.project="+project, "com.docker.compose.service="+service)
	if err != nil {
		t.Fatal(err)
	}
	var ips []string
	for _, c := range l {
		if c.State != "running" {
			continue
		}
		for _, n := range c.NetworkSettings.Networks {
			if n.IPAddress != "" {
				ips = append(ips, n.IPAddress)
			}
		}
	}
	if len(ips) == 0 {
		t.Fatalf("no running %s container of project %s", service, project)
	}
	return ips
}

func TestIsolationInsideRunner(t *testing.T) {
	if os.Getenv(insideEnv) == "" {
		t.Skip("runs only inside TestIsolation's container")
	}
	scope, proj := os.Getenv("DOJO_SCOPE"), os.Getenv("DOJO_COMPOSE_PROJECT")
	other := scope + otherScopeSuffix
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
	be, beOther := newIsoBackend(t, dc, scope, self, key, seed), newIsoBackend(t, dc, other, self, key, seed)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()

	boot := func(b *Backend) backend.Instance {
		id := uuid.New()
		t.Cleanup(func() {
			c, cc := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			defer cc()
			_ = b.Destroy(c, backend.Instance{MachineID: id})
		})
		inst, err := b.Create(ctx, backend.Spec{ID: id, Kind: backend.KindLab})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		t.Logf("machine %s at %s", inst.InstanceID[:12], inst.PrivateIP)
		return inst
	}
	a, b := boot(be), boot(be)
	c := boot(beOther)

	t.Run("capability set", func(t *testing.T) {
		out := run(ctx, t, be, a, `grep -E '^Cap(Eff|Prm|Bnd):' /proc/self/status`)
		t.Logf("inside the machine:\n%s", out)
		want := fmt.Sprintf("%016x", capMask())
		for _, f := range []string{"CapEff", "CapPrm", "CapBnd"} {
			if !strings.Contains(out, f+":\t"+want) {
				t.Errorf("%s is not %s in:\n%s", f, want, out)
			}
		}
		// A denial counts only when the tool exists and the kernel says no: a missing tool (127) or one that
		// cannot run (126) would otherwise pass as "denied".
		denial := regexp.MustCompile(`(?i)not permitted|permission denied`)
		for _, tc := range []struct{ tool, cmd string }{{"mount", "mount -t tmpfs none /mnt"}, {"unshare", "unshare -m true"},
			{"unshare", "unshare -U -r true"}, {"ip", "ip link add iso0 type dummy"}} {
			o := run(ctx, t, be, a, "command -v "+tc.tool+` >/dev/null || { echo "rc=127 missing"; exit 0; }
o=$(`+tc.cmd+` 2>&1); echo "rc=$?"; echo "$o"`)
			m := regexp.MustCompile(`rc=(\d+)`).FindStringSubmatch(o)
			if m == nil {
				t.Fatalf("%q: no rc in %q", tc.cmd, o)
			}
			t.Logf("%q: %s", tc.cmd, strings.ReplaceAll(strings.TrimSpace(o), "\n", " | "))
			if m[1] == "0" || m[1] == "126" || m[1] == "127" || !denial.MatchString(o) {
				t.Errorf("%q was not denied by the kernel: %q", tc.cmd, o)
			}
		}
	})

	t.Run("no egress", func(t *testing.T) {
		// Positive control: the machine does reach a listener on its own network, so a refusal below means the
		// probe works and the target is out of reach, not that the probe is broken.
		self, err := dc.ContainerInspect(ctx, os.Getenv("HOSTNAME"))
		if err != nil {
			t.Fatal(err)
		}
		own := self.NetworkSettings.Networks[machineName(a.MachineID)].IPAddress
		if own == "" {
			t.Fatalf("the runner has no address on %s", machineName(a.MachineID))
		}
		ln, err := net.Listen("tcp", net.JoinHostPort(own, "0"))
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		go func() {
			for {
				cn, err := ln.Accept()
				if err != nil {
					return
				}
				cn.Close()
			}
		}()
		if ok, rc := reach(ctx, t, be, a, own, ln.Addr().(*net.TCPAddr).Port); !ok {
			t.Fatalf("control: the machine cannot reach the runner side of its own network (rc=%d)", rc)
		}

		type target struct {
			what, ip string
			port     int
		}
		targets := []target{{"internet", "1.1.1.1", 443}, {"internet by name server", "8.8.8.8", 53},
			{"another machine (same scope)", b.PrivateIP, 22}, {"another machine (other scope)", c.PrivateIP, 22}}
		for _, svc := range []struct {
			name string
			port int
		}{{"api", 8080}, {"db", 5432}, {"runner", 8443}} {
			for _, ip := range serviceIPs(ctx, t, dc, proj, svc.name) {
				targets = append(targets, target{"compose service " + svc.name, ip, svc.port})
			}
		}
		// Liveness: the services must be listening, or "unreachable" proves nothing. The runner container is
		// on the default bridge, not on their networks, so this may be unreachable from here as well; that is
		// logged and only the machine-side assertion below stays.
		for _, svc := range []struct {
			name string
			port int
		}{{"api", 8080}, {"db", 5432}} {
			up := false
			for _, ip := range serviceIPs(ctx, t, dc, proj, svc.name) {
				if cn, err := net.DialTimeout("tcp", net.JoinHostPort(ip, strconv.Itoa(svc.port)), 2*time.Second); err == nil {
					cn.Close()
					up = true
				}
			}
			t.Logf("liveness from the runner container: %s:%d reachable=%v", svc.name, svc.port, up)
			// db sits on a compose network the throwaway runner does not join on Linux; its liveness is
			// already guaranteed by compose's healthcheck under `up --wait`. api shares a network, so it is a real control.
			if !up && svc.name == "api" {
				t.Errorf("control: %s:%d is not reachable from the runner container, so its refusal from the machine proves nothing", svc.name, svc.port)
			}
		}
		for _, tg := range targets {
			if ok, rc := reach(ctx, t, be, a, tg.ip, tg.port); ok {
				t.Errorf("machine reached %s at %s:%d", tg.what, tg.ip, tg.port)
			} else {
				kind := "refused or no route"
				if rc == 124 {
					kind = "TIMED OUT (dropped, not refused)"
				}
				t.Logf("%s at %s:%d: unreachable, %s (rc=%d)", tg.what, tg.ip, tg.port, kind, rc)
			}
		}
		// R21 (the mTLS listener binds only to the runner-network address) is not probed here: the real runner
		// is not on machine networks in this harness, so a probe at its machine-side address would test nothing.
		// The bind rule is covered by the runnerAddr unit tests in cmd/dojo-runner and the compose network layout;
		// the runner-network address probe above is the part an integration run can show.

		// DNS: getent must exist and resolve a name that is local to the machine (positive control), and the
		// names of the compose services, the host and the internet must not resolve (getent rc 2 = not found).
		host := strings.TrimSpace(run(ctx, t, be, a, "command -v getent >/dev/null || { echo MISSING; exit 0; }; hostname"))
		if host == "" || host == "MISSING" {
			t.Fatalf("getent or hostname is unusable on the machine: %q", host)
		}
		for _, h := range []string{"localhost", host} {
			if o := run(ctx, t, be, a, "getent hosts "+h+" >/dev/null 2>&1; echo rc=$?"); !strings.Contains(o, "rc=0") {
				t.Errorf("control: %q does not resolve on the machine: %s", h, o)
			}
		}
		for _, h := range []string{"api", "db", "runner", "example.com", "host.docker.internal"} {
			if o := run(ctx, t, be, a, "getent hosts "+h+" >/dev/null 2>&1; echo rc=$?"); !strings.Contains(o, "rc=2") {
				t.Errorf("%q should not resolve (getent rc 2), got %s", h, o)
			}
		}
	})

	t.Run("scope isolation", func(t *testing.T) {
		ids := func(l []backend.Instance) []string {
			var s []string
			for _, i := range l {
				s = append(s, i.MachineID.String())
			}
			slices.Sort(s)
			return s
		}
		got, err := be.List(ctx)
		if err != nil {
			t.Fatal(err)
		}
		want := []string{a.MachineID.String(), b.MachineID.String()}
		slices.Sort(want)
		if !slices.Equal(ids(got), want) {
			t.Errorf("List of the first scope = %v, want %v (the other scope's machine must be invisible)", ids(got), want)
		}
		gotOther, err := beOther.List(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(ids(gotOther), []string{c.MachineID.String()}) {
			t.Errorf("List of the second scope = %v, want only %s", ids(gotOther), c.MachineID)
		}
		if err := be.Destroy(ctx, c); err == nil || !strings.Contains(err.Error(), "belongs to another scope") {
			t.Errorf("Destroy of another scope's machine: %v, want the foreign-scope error", err)
		}
		if _, err := be.Create(ctx, backend.Spec{ID: c.MachineID, Kind: backend.KindLab}); err == nil || !strings.Contains(err.Error(), "belongs to another scope") {
			t.Errorf("Create over another scope's machine: %v, want the foreign-scope error", err)
		}
		nets, err := dc.NetworkList(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(nets, func(n docker.Network) bool { return n.Name == machineName(c.MachineID) }) {
			t.Error("the other scope's network was removed")
		}
		if vols, err := dc.VolumeList(ctx, "dojo.machine="+c.MachineID.String()); err != nil || len(vols) != 7 {
			t.Errorf("the other scope's volume: %v, %v", vols, err)
		}
		ci, err := dc.ContainerInspect(ctx, machineName(c.MachineID))
		if err != nil || !ci.State.Running || ci.Config.Labels["dojo.scope"] != other {
			t.Errorf("the other scope's machine was touched: %+v, %v", ci.State, err)
		}
		if _, err := dc.ContainerList(ctx); err == nil {
			t.Error("the client listed containers without a label filter")
		}
		if err := beOther.Destroy(ctx, c); err != nil {
			t.Errorf("owner Destroy: %v", err)
		}
	})

	t.Run("limit lift and re-apply", func(t *testing.T) {
		const mem, pids = int64(1 << 30), int64(512)
		read := `cd /sys/fs/cgroup; echo "mem=$(cat memory.max) pids=$(cat pids.max) swap=$(cat memory.swap.max)"`
		parse := func(out string) (m, p int64) {
			x := regexp.MustCompile(`mem=(\w+) pids=(\w+)`).FindStringSubmatch(out)
			if x == nil {
				t.Fatalf("cannot parse limits from %q", out)
			}
			num := func(s string) int64 {
				if s == "max" {
					return -1
				}
				n, _ := strconv.ParseInt(s, 10, 64)
				return n
			}
			return num(x[1]), num(x[2])
		}
		if m, p := parse(run(ctx, t, be, a, read)); m != mem || p != pids {
			t.Fatalf("limits at boot: memory.max=%d pids.max=%d, want %d and %d", m, p, mem, pids)
		}
		out := run(ctx, t, be, a, `cd /sys/fs/cgroup
{ echo max > memory.max; } 2>&1; echo "mem-write-rc=$?"
{ echo max > pids.max; } 2>&1; echo "pids-write-rc=$?"
`+read)
		lm, lp := parse(out)
		refused := lm != -1 && lp != -1
		t.Logf("limit lift, as root inside the machine:\n%s", out)
		t.Logf("RECORDED host behavior: write of memory.max/pids.max refused=%v (after the write memory.max=%d pids.max=%d; -1 is max). "+
			"Refused means this host's cgroup2 has nsdelegate or equivalent; lifted means R18's re-apply is the only bound.", refused, lm, lp)
		cg, _ := os.ReadFile("/proc/self/mountinfo")
		for _, l := range strings.Split(string(cg), "\n") {
			if strings.Contains(l, " /sys/fs/cgroup ") {
				t.Logf("runner's own cgroup mount: %s", l)
			}
		}

		// The runner's re-apply (R18): the same container update the reaper will send every 10 s.
		if err := dc.ContainerUpdate(ctx, a.InstanceID, docker.Update{Memory: mem, PidsLimit: pids, NanoCPUs: 1_000_000_000}); err != nil {
			t.Fatalf("container update: %v", err)
		}
		after := run(ctx, t, be, a, read)
		t.Logf("after the re-apply:\n%s", after)
		if m, p := parse(after); m != mem || p != pids {
			t.Errorf("after re-apply memory.max=%d pids.max=%d, want %d and %d", m, p, mem, pids)
		}
		ci, err := dc.ContainerInspect(ctx, a.InstanceID)
		if err != nil {
			t.Fatal(err)
		}
		if h := ci.HostConfig; h.Memory != mem || h.MemorySwap != mem || h.PidsLimit != pids {
			t.Errorf("host config after re-apply: %+v", h)
		}
	})
}
