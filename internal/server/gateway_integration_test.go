//go:build integration

package server_test

import (
	"crypto/ed25519"
	"crypto/rand"
	"net"
	"os"
	"os/exec"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/kibanyadev/dojo/internal/catalog"
	"github.com/kibanyadev/dojo/internal/runner/control"
)

// The real runner's SSH gateway through its published port, in front of a real machine (design 3.12, R25 and
// R26), and the two isolation checks of the gateway network.

func gatewayPort(t *testing.T) string {
	t.Helper()
	p := os.Getenv("DOJO_GATEWAY_PORT")
	if p == "" {
		t.Fatal("DOJO_GATEWAY_PORT is not set: run `make test-integration`")
	}
	return p
}

// gatewayHostKey derives the gateway's host key from the runner's seed, which is read from its compose volume.
func gatewayHostKey(t *testing.T) ssh.PublicKey {
	t.Helper()
	seed, err := exec.Command("docker", "run", "--rm", "--label", "dojo.scope="+composeProject(t), "-v", composeProject(t)+"_runner-secrets:/s:ro", //nolint:gosec // fixed docker CLI, test only
		"--entrypoint", "cat", "dojo-lab:local", "/s/host-seed").Output()
	if err != nil {
		t.Fatalf("read the host seed: %v", err)
	}
	priv, err := control.DeriveGatewayKey(seed)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := ssh.NewPublicKey(priv.Public())
	if err != nil {
		t.Fatal(err)
	}
	return pub
}

func gatewayClient(t *testing.T, user string, signer ssh.Signer) (*ssh.Client, error) {
	t.Helper()
	return ssh.Dial("tcp", net.JoinHostPort("127.0.0.1", gatewayPort(t)), &ssh.ClientConfig{
		User:            user,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: ssh.FixedHostKey(gatewayHostKey(t)),
		Timeout:         10 * time.Second,
	})
}

func newSigner(t *testing.T) (ssh.Signer, string) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return s, strings.TrimSpace(string(ssh.MarshalAuthorizedKey(s.PublicKey()))) + " ada@laptop"
}

// reachable runs a TCP probe inside the machine container; exit 0 means it connected.
func reachable(name, addr string) bool {
	cmd := exec.Command("docker", "exec", name, "bash", "-c", "timeout 4 bash -c 'exec 3<>/dev/tcp/"+addr+"'") //nolint:gosec // test, own container
	return cmd.Run() == nil
}

func TestGatewayHostedLab(t *testing.T) {
	freshCatalog(t)
	seedCatalog(t)
	tree := fstest.MapFS{
		"support-l1/c/ticket.yaml": {Data: []byte("id: support-l1/c\ntitle: Fix the folder\nrole: support-l1\norder: 1\nest_minutes: 20\ntags: [permissions]\nbrief: b\nhints: [h]\n")},
		"support-l1/c/setup.sh":    {Data: []byte("#!/bin/sh\ntrue\n")},
		"support-l1/c/check.sh":    {Data: []byte("#!/bin/sh\nexit 0\n")},
	}
	b, err := catalog.BuildBundle(tree, "support-l1/c")
	if err != nil {
		t.Fatal(err)
	}
	putBundle(t, b.Data)
	asOwner(t, "DELETE FROM events")
	t.Cleanup(func() { asOwner(t, "DELETE FROM events") })
	resetLearners(t, "1001", "1002")
	signUp(t, "ada")
	c := newCLIClient(t)
	ada := labUser{c, cliToken(t, c, "ada")}
	liveLabs(t)

	signer, authorized := newSigner(t)
	code, m := ada.start("support-l1/c", authorized)
	if code != 202 {
		t.Fatalf("start: %d %v", code, m)
	}
	id := labOf(t, m)["id"].(string)
	for end := time.Now().Add(180 * time.Second); !strings.HasPrefix(machineRow(t, id), "ready/"); time.Sleep(200 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("not ready: %s", asOwner(t, "SELECT state, step FROM machines WHERE id = '"+id+"'"))
		}
	}
	rid := strings.TrimSpace(asOwner(t, "SELECT runner_id FROM machines WHERE id = '"+id+"'"))

	// The lab's runner_id and the learner key reach the machine.
	cl, err := gatewayClient(t, rid, signer)
	if err != nil {
		t.Fatalf("dial with the learner key: %v", err)
	}
	defer cl.Close()
	sess, err := cl.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	out, err := sess.CombinedOutput("echo ok")
	_ = sess.Close()
	if err != nil || string(out) != "ok\n" {
		t.Fatalf("echo ok = %q, %v", out, err)
	}

	// Another key, and the right key for an unknown machine, are refused.
	other, _ := newSigner(t)
	for name, c := range map[string]struct {
		user string
		key  ssh.Signer
	}{"a wrong key": {rid, other}, "an unknown machine": {"00000000-0000-4000-8000-000000000000", signer}} {
		c2, err := gatewayClient(t, c.user, c.key)
		if err == nil {
			c2.Close()
			t.Fatalf("%s was accepted", name)
		}
		if !strings.Contains(err.Error(), "unable to authenticate") {
			t.Errorf("%s: %v, want a refusal to authenticate", name, err)
		}
	}

	// Isolation: the machine cannot reach the gateway listener, on any address of the runner, and the runner does not forward.
	machine := "dojo-m-" + rid
	if !reachable(machine, "127.0.0.1/22") {
		t.Fatal("the probe cannot connect to the machine's own sshd, so a refusal proves nothing")
	}
	runner := strings.TrimSpace(sh(t, "docker", "ps", "-q", "--filter", "label=com.docker.compose.project="+composeProject(t), "--filter", "label=com.docker.compose.service=runner"))
	ips := strings.Fields(sh(t, "docker", "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}} {{end}}", runner))
	if len(ips) < 3 {
		t.Fatalf("runner addresses: %v, want the runner, gateway and machine networks", ips)
	}
	for _, ip := range ips {
		if reachable(machine, ip+"/2222") {
			t.Errorf("the machine reached the gateway listener at %s", ip)
		}
	}
	// True egress: no public address and not the gateway network's bridge address either.
	bridge := sh(t, "docker", "network", "inspect", "-f", "{{(index .IPAM.Config 0).Gateway}}", composeProject(t)+"_gateway")
	for _, addr := range []string{"1.1.1.1/443", bridge + "/2222", bridge + "/22"} {
		if reachable(machine, addr) {
			t.Errorf("the machine reached %s", addr)
		}
	}
	fwd := sh(t, "docker", "run", "--rm", "--net", "container:"+runner, "--label", "dojo.scope="+composeProject(t), "--entrypoint", "cat", "dojo-lab:local", "/proc/sys/net/ipv4/ip_forward")
	if fwd != "0" {
		t.Fatalf("ip_forward in the runner = %q, want 0", fwd)
	}
}

func sh(t *testing.T, name string, args ...string) string {
	t.Helper()
	out, err := exec.Command(name, args...).CombinedOutput() //nolint:gosec // fixed docker CLI, test only
	if err != nil {
		t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}
