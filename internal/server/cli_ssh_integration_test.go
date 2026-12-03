//go:build integration

package server_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/kibanyadev/dojo/internal/catalog"
	"github.com/kibanyadev/dojo/internal/cli"
	"github.com/kibanyadev/dojo/internal/sshconfig"
	"github.com/kibanyadev/dojo/internal/state"
)

// s3Redirect sends the presigned bundle download to the stand-in's real port (the URL is signed for localhost:9000).
type s3Redirect struct{ api http.RoundTripper }

func (s s3Redirect) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host != "localhost:9000" {
		return s.api.RoundTrip(r)
	}
	d := net.Dialer{Timeout: 5 * time.Second}
	return (&http.Transport{DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return d.DialContext(ctx, network, "127.0.0.1:"+os.Getenv("DOJO_S3_PORT"))
	}}).RoundTrip(r)
}

// hostedCLIEnv is a learner with a key and a CLI token, a published bundle for the item support-l1/c built from
// tree, and hosted labs open; the app talks to the real API.
func hostedCLIEnv(t *testing.T, tree fstest.MapFS) (app *cli.App, ctx context.Context, out *syncBuf, sshDir string) {
	t.Helper()
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skip("the ssh command is not on PATH: install OpenSSH to run this test")
	}
	us := labFixture(t, "ada")
	b, err := catalog.BuildBundle(tree, "support-l1/c")
	if err != nil {
		t.Fatal(err)
	}
	putBundle(t, b.Data)
	liveLabs(t)

	t.Setenv("DOJO_HOME", filepath.Join(t.TempDir(), "home"))
	sshDir = t.TempDir()
	t.Setenv("DOJO_SSH_DIR", sshDir)
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	sp, _ := ssh.NewPublicKey(pub)
	if err := os.WriteFile(filepath.Join(sshDir, "id_ed25519"), pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sshDir, "id_ed25519.pub"), ssh.MarshalAuthorizedKey(sp), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := state.SaveToken(us["ada"].tok); err != nil {
		t.Fatal(err)
	}
	out = &syncBuf{}
	app = &cli.App{
		Out: out, Now: time.Now,
		HTTP:  &http.Client{Timeout: 15 * time.Second, Transport: s3Redirect{api: ipTransport{newBrowser(t).ip}}},
		Login: cli.LoginConfig{APIURL: apiURL(t)},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(cancel)
	return app, ctx, out, sshDir
}

// A hosted start through the CLI code path, then a command over the real gateway with the system ssh
// and the pinned known-hosts file (design 3.12, R28, R38; build order row 15).
func TestCLIHostedSSHThroughTheGateway(t *testing.T) {
	tree := fstest.MapFS{
		"support-l1/c/ticket.yaml": {Data: []byte("id: support-l1/c\ntitle: Fix the folder\nrole: support-l1\norder: 1\nest_minutes: 20\ntags: [permissions]\nbrief: b\nhints: [h]\n")},
		"support-l1/c/setup.sh":    {Data: []byte("#!/bin/sh\ntrue\n")},
		"support-l1/c/check.sh":    {Data: []byte("#!/bin/sh\nexit 0\n")},
	}
	app, ctx, out, sshDir := hostedCLIEnv(t, tree)

	if err := app.Run(ctx, []string{"start", "--hosted", "support-l1/c"}); err != nil {
		t.Fatalf("dojo start: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "Connect with dojo ssh or ssh dojo.") {
		t.Fatalf("ready copy missing:\n%s", out.String())
	}
	if st, _ := state.Load(); st.Current != "support-l1/c" {
		t.Errorf("current ticket %q (R38)", st.Current)
	}
	khPath := filepath.Join(sshDir, sshconfig.KnownHostsName)
	if fi, err := os.Stat(khPath); err != nil || (os.PathSeparator == '/' && fi.Mode().Perm() != 0o600) {
		t.Fatalf("known hosts: %v %v", fi, err)
	}

	be, err := app.HostedBackend(ctx)
	if err != nil {
		t.Fatal(err)
	}
	res, code, err := be.Run(ctx, []byte("echo via-gateway; id -u\n"))
	if err != nil || code != 0 || string(res) != "via-gateway\n0\n" {
		t.Fatalf("run: code %d err %v out %q", code, err, res)
	}

	// A different host key in the pinned file must stop the connection: no trust on first use.
	other, _, _ := ed25519.GenerateKey(rand.Reader)
	op, _ := ssh.NewPublicKey(other)
	kh, _ := os.ReadFile(khPath)
	host, _, _ := strings.Cut(string(kh), " ")
	if err := os.WriteFile(khPath, []byte(host+" "+strings.TrimSpace(string(ssh.MarshalAuthorizedKey(op)))+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h := be.(*cli.HostedSSH)
	if _, code, err := h.Run(ctx, []byte("echo no\n")); err == nil || code != -1 {
		t.Errorf("a changed host key was accepted: code %d err %v", code, err)
	}

	if err := app.Run(ctx, []string{"stop"}); err != nil {
		t.Errorf("dojo stop: %v", err)
	}
}
