//go:build integration

// Package checker tests the checker image (design 3.14, R73) as the runner will run it: read-only root,
// the reduced capability set, the keys on a small volume. `make test-checker-image` builds the image first.
package checker

import (
	"archive/tar"
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"net"
	"os/exec"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

const (
	image   = "dojo-checker:local"
	request = `{"version":1,"checks":[{"id":"a","item":"fixes","path":"/etc/none","absent":true}],"watch":[],"baseline":{}}`
)

func docker(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("docker", args...).CombinedOutput() //nolint:gosec // fixed docker CLI, test only
	if err != nil {
		t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func newKey(t *testing.T) (ssh.Signer, string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	sp, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return signer, strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sp)))
}

func hostKeyPEM(t *testing.T) ([]byte, ssh.PublicKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	blk, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	sp, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(blk), sp
}

// start runs the image with R73's options and the given authorized_keys line; it returns the address and
// the pinned host key.
func start(t *testing.T, authorized string) (string, ssh.PublicKey) {
	t.Helper()
	if out, err := exec.Command("docker", "image", "inspect", image).CombinedOutput(); err != nil { //nolint:gosec // fixed docker CLI
		t.Fatalf("%s is missing, run `make test-checker-image`: %v\n%s", image, err, out)
	}
	id := make([]byte, 4)
	_, _ = rand.Read(id)
	name := "dojo-checker-it-" + hex.EncodeToString(id)
	docker(t, "volume", "create", name+"-keys")
	t.Cleanup(func() {
		_ = exec.Command("docker", "rm", "-f", name).Run()             //nolint:gosec // our own container
		_ = exec.Command("docker", "volume", "rm", name+"-keys").Run() //nolint:gosec // our own volume
	})
	docker(t, "create", "--name", name, "--read-only",
		"--tmpfs", "/run", "--tmpfs", "/run/sshd:mode=755", "--tmpfs", "/tmp",
		"--cap-drop", "ALL", "--cap-add", "SETUID", "--cap-add", "SETGID", "--cap-add", "SYS_CHROOT",
		"--cap-add", "NET_BIND_SERVICE", "--cap-add", "DAC_READ_SEARCH",
		"--security-opt", "no-new-privileges", "--memory", "256m", "--pids-limit", "64", "--cpus", "1",
		"-v", name+"-keys:/usr/local/lib/dojo", "-p", "127.0.0.1::22", image)
	hk, hostPub := hostKeyPEM(t)
	// A tar stream, so the files are root's as the runner's archive upload makes them (sshd's StrictModes).
	var tarBuf bytes.Buffer
	tw := tar.NewWriter(&tarBuf)
	for _, f := range []struct {
		name string
		mode int64
		data []byte
	}{{"host_ed25519", 0o600, hk}, {"control.pub", 0o644, []byte(authorized + "\n")}} {
		if err := tw.WriteHeader(&tar.Header{Name: f.name, Mode: f.mode, Size: int64(len(f.data)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(f.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	cp := exec.Command("docker", "cp", "-", name+":/usr/local/lib/dojo") //nolint:gosec // fixed docker CLI, test only
	cp.Stdin = &tarBuf
	if out, err := cp.CombinedOutput(); err != nil {
		t.Fatalf("docker cp: %v\n%s", err, out)
	}
	docker(t, "start", name)
	addr := strings.TrimSpace(strings.Split(docker(t, "port", name, "22/tcp"), "\n")[0])
	if i := strings.LastIndex(addr, ":"); i >= 0 {
		addr = "127.0.0.1" + addr[i:]
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		c, err := net.DialTimeout("tcp", addr, time.Second)
		if err == nil {
			buf := make([]byte, 4)
			_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
			n, _ := c.Read(buf)
			_ = c.Close()
			if string(buf[:n]) == "SSH-" {
				return addr, hostPub
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("sshd did not answer on %s\n%s", addr, docker(t, "logs", name))
		}
		time.Sleep(250 * time.Millisecond)
	}
}

func dial(addr string, host ssh.PublicKey, user string, auth ssh.AuthMethod) (*ssh.Client, error) {
	return ssh.Dial("tcp", addr, &ssh.ClientConfig{
		User: user, Auth: []ssh.AuthMethod{auth}, HostKeyCallback: ssh.FixedHostKey(host), Timeout: 10 * time.Second,
	})
}

// forced asks for cmd (or a shell when cmd is empty) with the request on stdin and returns stdout.
func forced(t *testing.T, c *ssh.Client, cmd string) (string, string) {
	t.Helper()
	s, err := c.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var out, errb bytes.Buffer
	s.Stdin, s.Stdout, s.Stderr = strings.NewReader(request), &out, &errb
	if cmd == "" {
		err = s.Shell()
		if err == nil {
			err = s.Wait()
		}
	} else {
		err = s.Run(cmd)
	}
	if err != nil {
		t.Fatalf("%q: %v\nstdout: %s\nstderr: %s", cmd, err, out.String(), errb.String())
	}
	return out.String(), errb.String()
}

func assertAnswer(t *testing.T, label, out string) {
	t.Helper()
	var a struct {
		Version int `json:"version"`
		Results []struct {
			ID     string `json:"id"`
			Passed bool   `json:"passed"`
		} `json:"results"`
	}
	if err := json.Unmarshal([]byte(out), &a); err != nil || a.Version != 1 || len(a.Results) != 1 || a.Results[0].ID != "a" || !a.Results[0].Passed {
		t.Fatalf("%s: not dojo-check's answer: %q (%v)", label, out, err)
	}
}

// Both key formats must end in dojo-check whatever the client asks for: the documented restrict,command=
// line, and a bare key line, which only the ForceCommand in sshd_config holds.
func TestForcedCommandWhateverTheClientAsks(t *testing.T) {
	signer, pub := newKey(t)
	for name, line := range map[string]string{
		"restrict,command": `restrict,command="/usr/local/bin/dojo-check" ` + pub,
		"bare key":         pub,
	} {
		t.Run(name, func(t *testing.T) {
			addr, host := start(t, line)
			c, err := dial(addr, host, "root", ssh.PublicKeys(signer))
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			for _, cmd := range []string{"/bin/sh -c 'echo PWNED; id'", "cat /etc/shadow", "touch /tmp/pwned; echo PWNED", "",
				"scp -t /tmp/pwned", "/usr/lib/openssh/sftp-server", "internal-sftp", "LD_PRELOAD=/tmp/x.so id"} {
				out, _ := forced(t, c, cmd)
				if strings.Contains(out, "PWNED") || strings.Contains(out, "uid=") || strings.Contains(out, "root:") {
					t.Fatalf("%q ran a client command: %q", cmd, out)
				}
				assertAnswer(t, cmd, out)
			}
			s, err := c.NewSession()
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if err := s.RequestPty("xterm", 24, 80, ssh.TerminalModes{}); err == nil {
				t.Fatal("a pty was granted (PermitTTY no)")
			}
			if l, err := c.Dial("tcp", "127.0.0.1:22"); err == nil {
				_ = l.Close()
				t.Fatal("a forwarded connection was opened")
			}
		})
	}
}

// Nothing but dojo-check's answer is reachable: no subsystem (sftp), no environment from the client, and a
// script on stdin is read by dojo-check, never by a shell.
func TestNoSubsystemNoEnvironmentNoShellOnStdin(t *testing.T) {
	signer, pub := newKey(t)
	for name, line := range map[string]string{
		"restrict,command": `restrict,command="/usr/local/bin/dojo-check" ` + pub,
		"bare key":         pub,
	} {
		t.Run(name, func(t *testing.T) {
			addr, host := start(t, line)
			c, err := dial(addr, host, "root", ssh.PublicKeys(signer))
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			sub, err := c.NewSession()
			if err != nil {
				t.Fatal(err)
			}
			defer sub.Close()
			if err := sub.RequestSubsystem("sftp"); err == nil {
				t.Fatal("an sftp subsystem was granted")
			}
			for _, kv := range [][2]string{{"LD_PRELOAD", "/tmp/x.so"}, {"LANG", "C"}, {"LC_ALL", "C"}} {
				s, err := c.NewSession()
				if err != nil {
					t.Fatal(err)
				}
				if err := s.Setenv(kv[0], kv[1]); err == nil {
					_ = s.Close()
					t.Fatalf("sshd accepted the client's %s", kv[0])
				}
				_ = s.Close()
			}
			s, err := c.NewSession()
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			var out bytes.Buffer
			s.Stdin, s.Stdout = strings.NewReader("echo PWNED; id\n"), &out
			_ = s.Run("/bin/sh") // dojo-check may refuse the malformed request; only what ran matters
			if strings.Contains(out.String(), "PWNED") || strings.Contains(out.String(), "uid=") {
				t.Fatalf("stdin reached a shell: %q", out.String())
			}
		})
	}
}

// The effective sshd configuration, from sshd -T on the image: the base file's AcceptEnv, sftp subsystem and
// PAM stay out, and AllowUsers is root only.
func TestEffectiveSshdConfig(t *testing.T) {
	out := docker(t, "run", "--rm", "--entrypoint", "sh", image, "-c",
		"mkdir -p /run/sshd && ssh-keygen -q -t ed25519 -N '' -f /tmp/h && /usr/sbin/sshd -T -h /tmp/h")
	have := map[string]bool{}
	for _, l := range strings.Split(out, "\n") {
		have[l] = true
		k := strings.Fields(l)
		if len(k) > 0 && (k[0] == "acceptenv" || k[0] == "subsystem" || k[0] == "setenv") {
			t.Errorf("sshd -T lists %q", l)
		}
	}
	for _, want := range []string{"usepam no", "allowusers root", "forcecommand /usr/local/bin/dojo-check", "permittty no", "permituserenvironment no"} {
		if !have[want] {
			t.Errorf("sshd -T misses %q", want)
		}
	}
}

func TestOnlyRootWithTheKeyGetsIn(t *testing.T) {
	signer, pub := newKey(t)
	other, _ := newKey(t)
	addr, host := start(t, `restrict,command="/usr/local/bin/dojo-check" `+pub)
	good, err := dial(addr, host, "root", ssh.PublicKeys(signer))
	if err != nil {
		t.Fatalf("control: root with the right key must log in: %v", err)
	}
	_ = good.Close()
	for _, user := range []string{"ubuntu", "nobody", "sshd", "daemon"} {
		if c, err := dial(addr, host, user, ssh.PublicKeys(signer)); err == nil {
			_ = c.Close()
			t.Fatalf("user %s logged in", user)
		}
	}
	if c, err := dial(addr, host, "root", ssh.PublicKeys(other)); err == nil {
		_ = c.Close()
		t.Fatal("an unknown key logged in")
	}
	if c, err := dial(addr, host, "root", ssh.Password("root")); err == nil {
		_ = c.Close()
		t.Fatal("password authentication logged in")
	}
	if c, err := dial(addr, host, "root", ssh.KeyboardInteractive(func(string, string, []string, []bool) ([]string, error) {
		return []string{"root"}, nil
	})); err == nil {
		_ = c.Close()
		t.Fatal("keyboard-interactive authentication logged in")
	}
}
