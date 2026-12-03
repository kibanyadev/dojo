package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/kibanyadev/dojo/internal/sshconfig"
	"github.com/kibanyadev/dojo/internal/state"
)

const (
	gwKey  = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAILaD8GveL9PAJJuKPSB/4Z/XB9MqoQWYpeNkp4MR5Wgw"
	gwUser = "0a1b2c3d-0000-4000-8000-0123456789ab"
)

// TestMain lets the test binary stand in for ssh: with DOJO_FAKE_SSH set it prints its arguments and
// its stdin and exits with DOJO_FAKE_SSH_EXIT, which works the same on every OS.
func TestMain(m *testing.M) {
	if os.Getenv("DOJO_FAKE_SSH") != "" {
		in, _ := io.ReadAll(os.Stdin)
		if p := os.Getenv("DOJO_FAKE_SSH_STDIN"); p != "" {
			_ = os.WriteFile(p, in, 0o600)
		}
		if out, ok := os.LookupEnv("DOJO_FAKE_SSH_OUT"); ok {
			fmt.Print(out)
			code, _ := strconv.Atoi(os.Getenv("DOJO_FAKE_SSH_EXIT"))
			os.Exit(code)
		}
		fmt.Printf("%s\n--stdin--\n%s", strings.Join(os.Args[1:], "\n"), in)
		code, _ := strconv.Atoi(os.Getenv("DOJO_FAKE_SSH_EXIT"))
		os.Exit(code)
	}
	os.Exit(m.Run())
}

func testHosted(t *testing.T) *HostedSSH {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return &HostedSSH{Bin: exe, Gateway: sshconfig.Gateway{Host: "localhost", Port: 2222, User: gwUser, HostKey: gwKey},
		Identity: filepath.Join(t.TempDir(), "id_ed25519"), Dir: t.TempDir()}
}

func TestHostedSSHArgs(t *testing.T) {
	h := testHosted(t)
	got, err := h.args([]string{"-T"}, []string{"bash", "-s"})
	if err != nil {
		t.Fatal(err)
	}
	kh := `UserKnownHostsFile="` + filepath.ToSlash(filepath.Join(h.Dir, sshconfig.KnownHostsName)) + `"`
	want := []string{"-F", filepath.Join(h.Dir, "dojo_config"), "-o", kh, "-o", "StrictHostKeyChecking=yes", "-o", "IdentitiesOnly=yes",
		"-i", h.Identity, "-p", "2222", "-T", gwUser + "@localhost", "bash", "-s"}
	if strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Errorf("args\n got %q\nwant %q", got, want)
	}
}

func TestHostedSSHRefusesUntrustedValues(t *testing.T) {
	for name, mut := range map[string]func(*HostedSSH){
		"host as an option": func(h *HostedSSH) { h.Gateway.Host = "-oProxyCommand=touch x" },
		"user with a space": func(h *HostedSSH) { h.Gateway.User += " -v" },
		"bad port":          func(h *HostedSSH) { h.Gateway.Port = 70000 },
		"other host key":    func(h *HostedSSH) { h.Gateway.HostKey = "ssh-rsa AAAA" },
		"quote in the dir":  func(h *HostedSSH) { h.Dir = filepath.Join(h.Dir, `a"b`) },
	} {
		h := testHosted(t)
		mut(h)
		if _, err := h.args(nil, nil); err == nil {
			t.Errorf("%s: accepted", name)
		}
		if _, _, err := h.Run(context.Background(), []byte("true")); err == nil {
			t.Errorf("%s: Run went on", name)
		}
	}
}

func TestHostedSSHRun(t *testing.T) {
	t.Setenv("DOJO_FAKE_SSH", "1")
	h := testHosted(t)
	out, code, err := h.Run(context.Background(), []byte("echo hi\n"))
	if err != nil || code != 0 || !strings.HasSuffix(string(out), "bash\n-s\n--stdin--\necho hi\n") {
		t.Fatalf("code %d err %v out %q", code, err, out)
	}
	t.Setenv("DOJO_FAKE_SSH_EXIT", "3")
	if _, code, err := h.Run(context.Background(), nil); err != nil || code != 3 {
		t.Errorf("exit 3: code %d err %v", code, err)
	}
	t.Setenv("DOJO_FAKE_SSH_EXIT", "255")
	if _, code, err := h.Run(context.Background(), nil); err == nil || code != -1 {
		t.Errorf("exit 255: code %d err %v", code, err)
	}
}

func TestHostedSSHAvailableAndLocalOps(t *testing.T) {
	h := &HostedSSH{Bin: "dojo-no-such-ssh"}
	if err := h.Available(); err == nil || err.Error() != hostedNoSSH {
		t.Errorf("Available = %v", err)
	}
	for _, err := range []error{h.Recreate(context.Background()), h.Reboot(context.Background()), h.Delete(context.Background()), h.AuthorizeKey(context.Background(), nil)} {
		if !errors.Is(err, errNoHostedOp) {
			t.Errorf("local op = %v", err)
		}
	}
}

func readyLab(ssh string) string {
	return labJSON("ready", steps("done", "done", "done", "done")+`,"expires_at":"2026-11-16T14:32:00Z"`+ssh)
}

func sshBlock(host string) string {
	return fmt.Sprintf(`,"ssh":{"host":%q,"port":2222,"user":%q,"host_key":%q}`, host, gwUser, gwKey)
}

func TestHostedReadyWritesEntryKnownHostsAndCurrentTicket(t *testing.T) {
	f := &fakeHosted{open: true, postCode: 202, postBody: readyLab(sshBlock("localhost")), labs: []string{readyLab(sshBlock("localhost"))}}
	e := hostedEnv(t, f)
	if err := e.run(t, "start", "--hosted", "white/a"); err != nil {
		t.Fatalf("%v\n%s", err, e.out)
	}
	out := e.out.String()
	for _, want := range []string{", or after 15 minutes without typing.", "Connect with dojo ssh or ssh dojo."} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	dir := os.Getenv("DOJO_SSH_DIR")
	kh, err := os.ReadFile(filepath.Join(dir, sshconfig.KnownHostsName))
	if err != nil || string(kh) != "[localhost]:2222 "+gwKey+"\n" {
		t.Errorf("known hosts %q %v", kh, err)
	}
	cfg, _ := os.ReadFile(filepath.Join(dir, sshconfig.FileName))
	for _, want := range []string{"Host dojo", "User " + gwUser, "IdentityFile", "StrictHostKeyChecking yes"} {
		if !strings.Contains(string(cfg), want) {
			t.Errorf("dojo_config lacks %q:\n%s", want, cfg)
		}
	}
	st, _ := state.Load()
	if st.Current != "white/a" || st.SSHKey != filepath.Join(dir, "id_ed25519") {
		t.Errorf("current %q key %q", st.Current, st.SSHKey)
	}
	if tars, _ := bundlesIn(t); len(tars) != 1 {
		t.Errorf("bundle not cached: %v", tars)
	}
}

func TestHostedReadyRefusesABadGatewayBlock(t *testing.T) {
	bad := fmt.Sprintf(`,"ssh":{"host":"-oProxyCommand=x","port":2222,"user":%q,"host_key":%q}`, gwUser, gwKey)
	f := &fakeHosted{open: true, postCode: 202, postBody: readyLab(bad), labs: []string{readyLab(bad)}}
	e := hostedEnv(t, f)
	if err := e.run(t, "start", "--hosted", "white/a"); err != nil {
		t.Fatalf("%v\n%s", err, e.out)
	}
	if !strings.Contains(e.out.String(), "Warning: ssh dojo is not set up") || strings.Contains(e.out.String(), "Connect with") {
		t.Errorf("out %q", e.out)
	}
	for _, name := range []string{sshconfig.KnownHostsName, sshconfig.FileName} {
		if _, err := os.Stat(filepath.Join(os.Getenv("DOJO_SSH_DIR"), name)); err == nil {
			t.Errorf("%s written for a bad gateway", name)
		}
	}
}

func TestHostedSSHMessages(t *testing.T) {
	for _, c := range []struct{ lab, want string }{
		{labJSON("preparing", ""), hostedNotReady},
		{labJSON("queued", ""), hostedNotReady},
		{labJSON("ready", steps("done", "done", "done", "skipped")), hostedNoSSHKey},
		{`{"lab":null}`, hostedStopped},
	} {
		f := &fakeHosted{open: true, labs: []string{c.lab}}
		e := hostedEnv(t, f)
		if err := (&state.State{HostedLab: &state.HostedLab{ID: "L1", ItemID: "white/a"}}).Save(); err != nil {
			t.Fatal(err)
		}
		if err := e.run(t, "ssh"); !errors.Is(err, ErrNotReady) || !strings.Contains(e.out.String(), c.want) {
			t.Errorf("%s: err %v out %q", c.want, err, e.out)
		}
	}
}

func TestHostedSSHRunsTheSystemSSH(t *testing.T) {
	t.Setenv("DOJO_FAKE_SSH", "1")
	f := &fakeHosted{open: true, labs: []string{readyLab(sshBlock("localhost"))}}
	e := hostedEnv(t, f)
	if err := (&state.State{HostedLab: &state.HostedLab{ID: "L1", ItemID: "white/a"}}).Save(); err != nil {
		t.Fatal(err)
	}
	b, err := e.app.HostedBackend(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	h := b.(*HostedSSH)
	h.Bin, _ = os.Executable()
	out, code, err := h.Run(context.Background(), []byte("true"))
	if err != nil || code != 0 || !strings.Contains(string(out), gwUser+"@localhost") || !strings.Contains(string(out), "-p\n2222") {
		t.Errorf("code %d err %v out %q", code, err, out)
	}
}

func TestHostedEndRemovesTheEntryAndKnownHosts(t *testing.T) {
	for name, lab := range map[string]string{"stopped": `{"lab":null}`, "failed": labJSON("failed", `,"end_reason":"setup"`)} {
		f := &fakeHosted{open: true, postCode: 202, postBody: readyLab(sshBlock("localhost")), labs: []string{lab}}
		e := hostedEnv(t, f)
		if err := e.run(t, "start", "--hosted", "white/a"); err != nil {
			t.Fatalf("%s: %v\n%s", name, err, e.out)
		}
		dir := os.Getenv("DOJO_SSH_DIR")
		if _, err := os.Stat(filepath.Join(dir, sshconfig.KnownHostsName)); err != nil {
			t.Fatalf("%s: no known hosts after start: %v", name, err)
		}
		_ = e.run(t, "status")
		if _, err := os.Stat(filepath.Join(dir, sshconfig.KnownHostsName)); err == nil {
			t.Errorf("%s: dojo_known_hosts kept", name)
		}
		if b, _ := os.ReadFile(filepath.Join(dir, sshconfig.FileName)); len(b) != 0 {
			t.Errorf("%s: dojo_config kept: %q", name, b)
		}
	}
}

func TestHostedStopRemovesTheEntry(t *testing.T) {
	f := &fakeHosted{open: true, postCode: 202, postBody: readyLab(sshBlock("localhost")), labs: []string{readyLab(sshBlock("localhost"))}}
	e := hostedEnv(t, f)
	if err := e.run(t, "start", "--hosted", "white/a"); err != nil {
		t.Fatal(err)
	}
	if err := e.run(t, "stop"); err != nil {
		t.Fatal(err)
	}
	dir := os.Getenv("DOJO_SSH_DIR")
	if _, err := os.Stat(filepath.Join(dir, sshconfig.KnownHostsName)); err == nil {
		t.Error("dojo_known_hosts kept after stop")
	}
	if b, _ := os.ReadFile(filepath.Join(dir, sshconfig.FileName)); len(b) != 0 {
		t.Errorf("dojo_config kept: %q", b)
	}
}
