package cli

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

// refusingGateway is an in-process SSH server that refuses every login, as the gateway does for a
// stranger. It returns the gateway block of a rules answer for it.
func refusingGateway(t *testing.T) (block, hostKey string) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &ssh.ServerConfig{PasswordCallback: func(ssh.ConnMetadata, []byte) (*ssh.Permissions, error) {
		return nil, errors.New("refused")
	}}
	cfg.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				if conn, chans, reqs, err := ssh.NewServerConn(c, cfg); err == nil {
					go ssh.DiscardRequests(reqs)
					go func() {
						for range chans {
						}
					}()
					_ = conn.Wait()
				}
			}()
		}
	}()
	hostKey = strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey())))
	return fmt.Sprintf(`{"host":"127.0.0.1","port":%d,"host_key":"%s"}`, ln.Addr().(*net.TCPAddr).Port, hostKey), hostKey
}

func withSSHBin(t *testing.T) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	old := hostedSSHBin
	hostedSSHBin = exe
	t.Cleanup(func() { hostedSSHBin = old })
}

func checkWithGateway(t *testing.T, gateway string) (*fakeExam, *env, error) {
	t.Helper()
	withSSHBin(t)
	rules := strings.Replace(rulesOK, `"current":null`, `"current":null,"gateway":`+gateway, 1)
	f := &fakeExam{rules: rules, attemptsBd: att("preflight", ""), preBody: att("preflight", preflightAll)}
	e := examEnv(t, f)
	return f, e, e.run(t, "exam", "check")
}

func TestExamCheckHandshakeOK(t *testing.T) {
	block, _ := refusingGateway(t)
	f, e, err := checkWithGateway(t, block)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(e.out.String(), "ssh works: the exam gateway answered and its key matches.\n") || f.preflight["ssh"] != "ok" {
		t.Errorf("ssh=%v\n%s", f.preflight["ssh"], e.out)
	}
}

func TestExamCheckHandshakeWrongHostKeyIsAdvisory(t *testing.T) {
	block, key := refusingGateway(t)
	_, other := refusingGateway(t)
	f, e, err := checkWithGateway(t, strings.Replace(block, key, other, 1))
	if err != nil {
		t.Fatalf("an advisory line blocked the check: %v", err)
	}
	if !strings.Contains(e.out.String(), "The exam gateway key is not the one Dojo published.") || f.preflight["ssh"] != "failed" ||
		!strings.Contains(e.out.String(), "Ready. Start the exam") {
		t.Errorf("ssh=%v\n%s", f.preflight["ssh"], e.out)
	}
}

func TestExamCheckHandshakeUnreachable(t *testing.T) {
	block, _ := refusingGateway(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	var cur int
	_, _ = fmt.Sscanf(block[strings.Index(block, `"port":`)+7:], "%d", &cur)
	f, e, err := checkWithGateway(t, strings.Replace(block, fmt.Sprintf(`"port":%d`, cur), fmt.Sprintf(`"port":%d`, port), 1))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(e.out.String(), "ssh cannot reach the exam gateway from this network.") || f.preflight["ssh"] != "failed" {
		t.Errorf("ssh=%v\n%s", f.preflight["ssh"], e.out)
	}
}

func TestExamCheckRefusesAGatewayItCannotUse(t *testing.T) {
	f, e, err := checkWithGateway(t, `{"host":"-oProxyCommand=x","port":22,"host_key":"ssh-ed25519 AAAA"}`)
	if err != nil || f.preflight["ssh"] != "failed" || !strings.Contains(e.out.String(), "gateway address dojo cannot use") {
		t.Errorf("%v ssh=%v\n%s", err, f.preflight["ssh"], e.out)
	}
}

func readConfig(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(os.Getenv("DOJO_SSH_DIR"), "dojo_config"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func connectWithLab(t *testing.T, state string) (*env, *fakeExam) {
	t.Helper()
	withSSHBin(t)
	t.Setenv("DOJO_FAKE_SSH", "1")
	t.Setenv("DOJO_FAKE_SSH_OUT", "")
	f := &fakeExam{current: []string{att("running", machineJSON(gwUser)), att(state, "")}}
	e := examEnv(t, f)
	lab := "# Managed by dojo: rewritten on every dojo start and dojo ssh.\nHost dojo\n  HostName localhost\n  Port 2222\n"
	if err := os.WriteFile(filepath.Join(os.Getenv("DOJO_SSH_DIR"), "dojo_config"), []byte(lab), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := e.run(t, "exam"); err != nil {
		t.Fatal(err)
	}
	return e, f
}

func TestExamEntryDoesNotClobberTheLabEntry(t *testing.T) {
	connectWithLab(t, "running")
	cfg := readConfig(t)
	if !strings.Contains(cfg, "Host dojo\n") || !strings.Contains(cfg, "Host exam\n") {
		t.Errorf("dojo_config:\n%s", cfg)
	}
}

func TestExamEntryIsRemovedWhenTheExamEnds(t *testing.T) {
	for _, state := range []string{"submitted", "grade_pending", "published", "lost", "voided"} {
		e, _ := connectWithLab(t, state)
		if err := e.run(t, "status"); err != nil {
			t.Fatal(err)
		}
		cfg := readConfig(t)
		if strings.Contains(cfg, "Host exam") || !strings.Contains(cfg, "Host dojo\n") {
			t.Errorf("%s: dojo_config:\n%s", state, cfg)
		}
	}
}

func TestExamEntryStaysWhilePaused(t *testing.T) {
	e, _ := connectWithLab(t, "paused")
	if err := e.run(t, "status"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(readConfig(t), "Host exam\n") {
		t.Error("the entry went while the exam was paused")
	}
}

func TestExamEntryIsRemovedAfterSubmitAndKnownHostsWithIt(t *testing.T) {
	withSSHBin(t)
	t.Setenv("DOJO_FAKE_SSH", "1")
	t.Setenv("DOJO_FAKE_SSH_OUT", "")
	f := &fakeExam{current: []string{att("running", machineJSON(gwUser)+partsJSON)}, submitBody: att("submitted", "")}
	e := examEnv(t, f)
	if err := e.run(t, "exam"); err != nil {
		t.Fatal(err)
	}
	if err := e.run(t, "exam", "submit", "--yes"); err != nil {
		t.Fatal(err)
	}
	if cfg := readConfig(t); strings.Contains(cfg, "Host exam") {
		t.Errorf("dojo_config after submit:\n%s", cfg)
	}
	if _, err := os.Stat(filepath.Join(os.Getenv("DOJO_SSH_DIR"), "dojo_known_hosts")); err == nil {
		t.Error("the pinned gateway key outlived the last entry")
	}
}
