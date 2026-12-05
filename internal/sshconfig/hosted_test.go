package sshconfig

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const (
	gwKey  = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAILaD8GveL9PAJJuKPSB/4Z/XB9MqoQWYpeNkp4MR5Wgw"
	gwUser = "0a1b2c3d-0000-4000-8000-0123456789ab"
)

func gw() Gateway { return Gateway{Host: "localhost", Port: 2222, User: gwUser, HostKey: gwKey} }

func TestGatewayValidateRefusals(t *testing.T) {
	for name, mut := range map[string]func(*Gateway){
		"option as host":      func(g *Gateway) { g.Host = "-oProxyCommand=x" },
		"host with space":     func(g *Gateway) { g.Host = "a b" },
		"host with newline":   func(g *Gateway) { g.Host = "a\nb" },
		"empty host":          func(g *Gateway) { g.Host = "" },
		"host with slash":     func(g *Gateway) { g.Host = "a/b" },
		"port zero":           func(g *Gateway) { g.Port = 0 },
		"port too big":        func(g *Gateway) { g.Port = 65536 },
		"user not a uuid":     func(g *Gateway) { g.User = "root" },
		"upper-case user":     func(g *Gateway) { g.User = strings.ToUpper(gwUser) },
		"user with option":    func(g *Gateway) { g.User = gwUser + " -oX=y" },
		"rsa host key":        func(g *Gateway) { g.HostKey = "ssh-rsa AAAAB3NzaC1yc2EAAAADAQABAAABAQ" },
		"key with comment":    func(g *Gateway) { g.HostKey += " me@laptop" },
		"key with newline":    func(g *Gateway) { g.HostKey += "\nevil ssh-ed25519 AAAA" },
		"key with a marker":   func(g *Gateway) { g.HostKey = "@cert-authority * " + gwKey },
		"empty host key":      func(g *Gateway) { g.HostKey = "" },
		"garbage host key":    func(g *Gateway) { g.HostKey = "ssh-ed25519 notbase64!!" },
		"key with an options": func(g *Gateway) { g.HostKey = `command="x" ` + gwKey },
	} {
		g := gw()
		mut(&g)
		if err := g.Validate(); err == nil {
			t.Errorf("%s: accepted %+v", name, g)
		}
	}
	if err := gw().Validate(); err != nil {
		t.Errorf("valid gateway refused: %v", err)
	}
}

func TestWriteKnownHosts(t *testing.T) {
	dir := filepath.Join(t.TempDir(), ".ssh")
	if err := WriteKnownHosts(dir, gw()); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, KnownHostsName)
	if got := read(t, path); got != "[localhost]:2222 "+gwKey+"\n" {
		t.Errorf("known hosts = %q", got)
	}
	if runtime.GOOS != "windows" {
		if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
			t.Errorf("mode %v", fi.Mode().Perm())
		}
	}
	g := gw()
	g.Port = 22
	if err := WriteKnownHosts(dir, g); err != nil || read(t, path) != "localhost "+gwKey+"\n" {
		t.Errorf("port 22: %v %q", err, read(t, path))
	}
}

func TestWriteKnownHostsRefusesBeforeWriting(t *testing.T) {
	dir := filepath.Join(t.TempDir(), ".ssh")
	g := gw()
	g.Host = "a b"
	if err := WriteKnownHosts(dir, g); err == nil {
		t.Fatal("accepted a bad host")
	}
	if _, err := os.Stat(filepath.Join(dir, KnownHostsName)); err == nil {
		t.Error("the file was written")
	}
}

func TestHostedBlock(t *testing.T) {
	got, err := HostedBlock(gw(), "/home/a b/.ssh/id_ed25519", "/home/a b/.ssh")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Host dojo\n", "  HostName localhost\n", "  Port 2222\n", "  User " + gwUser + "\n",
		"  IdentityFile \"/home/a b/.ssh/id_ed25519\"\n", "  IdentitiesOnly yes\n",
		"  UserKnownHostsFile \"/home/a b/.ssh/dojo_known_hosts\"\n", "  StrictHostKeyChecking yes\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("block lacks %q:\n%s", want, got)
		}
	}
	for _, bad := range []string{"/k/\"x", "/k/a%b", "/k/${H}", "/k/a\nProxyCommand x"} {
		if _, err := HostedBlock(gw(), bad, "/d"); err == nil {
			t.Errorf("identity %q accepted", bad)
		}
	}
}

func TestExamBlockIsTheHostedBlockUnderTheExamAlias(t *testing.T) {
	exam, err := ExamBlock(gw(), "/home/a/.ssh/id_ed25519", "/home/a/.ssh")
	if err != nil {
		t.Fatal(err)
	}
	lab, _ := HostedBlock(gw(), "/home/a/.ssh/id_ed25519", "/home/a/.ssh")
	want := strings.Replace(strings.Replace(lab, "Host dojo\n", "Host exam\n", 1), "dojo start and dojo ssh", "dojo exam", 1)
	if exam != want {
		t.Errorf("exam block\n got %q\nwant %q", exam, want)
	}
}
