package control

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func TestCheckerKeyLine(t *testing.T) {
	_, pub := newClient(t)
	line := string(CheckerKeyLine(pub))
	want := `restrict,command="/usr/local/bin/dojo-check" ` + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub))) + "\n"
	if line != want {
		t.Fatalf("line = %q, want %q", line, want)
	}
	if _, comment, opts, rest, err := ssh.ParseAuthorizedKey([]byte(line)); err != nil || comment != "" || len(rest) != 0 ||
		len(opts) != 2 || opts[0] != "restrict" || opts[1] != `command="/usr/local/bin/dojo-check"` {
		t.Fatalf("parsed = %v %q %v", opts, comment, err)
	}
}

func TestCheckSendsTheRequestToDojoCheck(t *testing.T) {
	c, pub := newClient(t)
	hk, _ := DeriveHostKey(seed, "chk")
	addr := fakeSSHD(t, hk, pub, func(cmd, in string, out, _ io.Writer, _ ssh.Channel) uint32 {
		if cmd != CheckCommand {
			return 99
		}
		io.WriteString(out, "answer:"+in)
		return 0
	})
	r, err := c.Check(context.Background(), addr, "chk", []byte(`{"version":1}`), 5*time.Second)
	if err != nil || r.ExitCode != 0 || string(r.Answer) != `answer:{"version":1}` || r.Over || len(r.Stderr) != 0 {
		t.Fatalf("Check = %+v, %v", r, err)
	}
}

func TestCheckKeepsStdoutWholeAndApartFromStderr(t *testing.T) {
	c, pub := newClient(t)
	hk, _ := DeriveHostKey(seed, "chk")
	tests := map[string]struct {
		out, errOut string
		answer      string
		over        bool
	}{
		"stderr is not the answer": {`{"version":1}`, "warning\n", `{"version":1}`, false},
		"exactly the bound":        {strings.Repeat("a", MaxAnswer), "", strings.Repeat("a", MaxAnswer), false},
		"one byte over the bound":  {strings.Repeat("a", MaxAnswer+1), "", strings.Repeat("a", MaxAnswer), true},
		"far over the bound":       {`{"head":1}` + strings.Repeat("a", 3*MaxAnswer), "", `{"head":1}` + strings.Repeat("a", MaxAnswer-10), true},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			addr := fakeSSHD(t, hk, pub, func(_, _ string, out, errw io.Writer, _ ssh.Channel) uint32 {
				io.WriteString(out, tt.out)
				io.WriteString(errw, tt.errOut)
				return 0
			})
			r, err := c.Check(context.Background(), addr, "chk", []byte(`{}`), 5*time.Second)
			if err != nil || string(r.Answer) != tt.answer || r.Over != tt.over || string(r.Stderr) != tt.errOut {
				t.Fatalf("Check = answer %d bytes, over %v, stderr %q, %v", len(r.Answer), r.Over, r.Stderr, err)
			}
		})
	}
}

func TestCheckStderrIsATail(t *testing.T) {
	c, pub := newClient(t)
	hk, _ := DeriveHostKey(seed, "chk")
	addr := fakeSSHD(t, hk, pub, func(_, _ string, _, errw io.Writer, _ ssh.Channel) uint32 {
		io.WriteString(errw, strings.Repeat("x", 4*StderrTail)+"last line\n")
		return 3
	})
	r, err := c.Check(context.Background(), addr, "chk", []byte(`{}`), 5*time.Second)
	if err != nil || r.ExitCode != 3 || len(r.Stderr) != StderrTail || !strings.HasSuffix(string(r.Stderr), "last line\n") {
		t.Fatalf("Check = exit %d, stderr %d bytes, %v", r.ExitCode, len(r.Stderr), err)
	}
}

func TestPing(t *testing.T) {
	c, pub := newClient(t)
	hk, _ := DeriveHostKey(seed, "chk")
	ran := false
	addr := fakeSSHD(t, hk, pub, func(string, string, io.Writer, io.Writer, ssh.Channel) uint32 { ran = true; return 0 })
	if err := c.Ping(context.Background(), addr, "chk"); err != nil {
		t.Fatalf("Ping = %v", err)
	}
	if err := c.Ping(context.Background(), addr, "another"); err == nil || !strings.Contains(err.Error(), "host key") {
		t.Fatalf("Ping with the wrong derived key = %v", err)
	}
	if err := c.Ping(context.Background(), "127.0.0.1:1", "chk"); err == nil {
		t.Fatal("Ping of a closed port succeeded")
	}
	if ran {
		t.Fatal("Ping ran a command")
	}
}
