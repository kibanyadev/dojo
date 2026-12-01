package sshkey

import (
	"crypto/dsa" //nolint:staticcheck // a real DSA key proves the type allowlist refuses it
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"errors"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

func line(t *testing.T, pub any, comment string) string {
	t.Helper()
	k, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(k))) + comment
}

func wire(t *testing.T, typ string, fields ...any) string {
	t.Helper()
	b := ssh.Marshal(struct{ Type string }{typ})
	for _, f := range fields {
		switch v := f.(type) {
		case []byte:
			b = append(b, ssh.Marshal(struct{ V []byte }{v})...)
		case string:
			b = append(b, ssh.Marshal(struct{ V string }{v})...)
		default:
			t.Fatalf("bad field %T", f)
		}
	}
	return typ + " " + base64.StdEncoding.EncodeToString(b)
}

func rsaKey(t *testing.T, bits int) *rsa.PublicKey {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, bits)
	if err != nil {
		t.Fatal(err)
	}
	return &k.PublicKey
}

func TestParseAccepts(t *testing.T) {
	edPub, _, _ := ed25519.GenerateKey(rand.Reader)
	ed := line(t, edPub, "")
	curves := map[string]elliptic.Curve{"ecdsa-sha2-nistp256": elliptic.P256(), "ecdsa-sha2-nistp384": elliptic.P384(), "ecdsa-sha2-nistp521": elliptic.P521()}
	rsa3072 := line(t, rsaKey(t, 3072), "")

	skEd := wire(t, "sk-ssh-ed25519@openssh.com", make([]byte, 32), "ssh:")
	p256 := elliptic.Marshal(elliptic.P256(), elliptic.P256().Params().Gx, elliptic.P256().Params().Gy) //nolint:staticcheck
	skEc := wire(t, "sk-ecdsa-sha2-nistp256@openssh.com", "nistp256", p256, "ssh:")

	tests := []struct {
		name, in string
	}{
		{"ed25519", ed},
		{"ed25519 with comment", ed + " me@laptop"},
		{"ed25519 with spaced comment", ed + " me at my laptop"},
		{"trailing newline", ed + "\n"},
		{"trailing CRLF", ed + "\r\n"},
		{"surrounding spaces", "  " + ed + "  "},
		{"rsa 3072", rsa3072},
		{"sk ed25519", skEd},
		{"sk ecdsa p256", skEc},
	}
	for name, c := range curves {
		k, err := ecdsa.GenerateKey(c, rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		tests = append(tests, struct{ name, in string }{name, line(t, &k.PublicKey, " c")})
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Parse(tc.in)
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			fields := strings.Fields(strings.TrimSpace(tc.in))
			if want := fields[0] + " " + fields[1]; got != want {
				t.Errorf("normalized = %q, want %q", got, want)
			}
			if strings.ContainsAny(got, "\r\n") || strings.Count(got, " ") != 1 {
				t.Errorf("normalized form not one type+blob: %q", got)
			}
			// Idempotent.
			again, err := Parse(got)
			if err != nil || again != got {
				t.Errorf("reparse = %q, %v", again, err)
			}
		})
	}
}

func TestParseRejects(t *testing.T) {
	edPub, _, _ := ed25519.GenerateKey(rand.Reader)
	ed := line(t, edPub, "")
	blob := strings.Fields(ed)[1]
	ec, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	rsa2048 := line(t, rsaKey(t, 2048), "")
	rsa1024 := line(t, rsaKey(t, 1024), "")
	dss := wire(t, "ssh-dss", []byte{0x01, 0x03}, []byte{0x01, 0x05}, []byte{0x01, 0x02}, []byte{0x01, 0x04})
	cert := "ssh-ed25519-cert-v01@openssh.com " + blob
	bigComment := ed + " " + strings.Repeat("a", MaxLen)

	tests := []struct {
		name, in string
	}{
		{"empty", ""},
		{"whitespace only", " \n"},
		{"two lines", ed + "\n" + ed},
		{"two lines with trailing newline", ed + "\n" + ed + "\n"},
		{"comment then newline then key", ed + " c\n" + ed},
		{"blank line then key", "\n" + ed},
		{"lone CR inside", ed + "\r" + ed},
		{"options prefix command", `command="rm -rf /" ` + ed},
		{"options prefix no-pty", "no-pty " + ed},
		{"options prefix from", `from="*" ` + ed},
		{"options with comma", "no-pty,no-agent-forwarding " + ed},
		{"NUL in comment", ed + " a\x00b"},
		{"NUL leading", "\x00" + ed},
		{"control char in comment", ed + " a\x07b"},
		{"tab in comment", ed + " a\tb"},
		{"DEL in comment", ed + " a\x7fb"},
		{"escape in comment", ed + " \x1b[31m"},
		{"invalid utf8 comment", ed + " \xff\xfe"},
		{"oversize", bigComment},
		{"garbage base64", "ssh-ed25519 !!!notbase64!!!"},
		{"truncated base64", "ssh-ed25519 " + blob[:20]},
		{"blob only", blob},
		{"type only", "ssh-ed25519"},
		{"type mismatch", "ssh-rsa " + blob},
		{"unknown type", "ssh-foo " + blob},
		{"dsa", dss},
		{"rsa 2048", rsa2048},
		{"rsa 1024", rsa1024},
		{"certificate", cert},
		{"ecdsa wrong type label", "ecdsa-sha2-nistp384 " + strings.Fields(line(t, &ec.PublicKey, ""))[1]},
		{"private key", "-----BEGIN OPENSSH PRIVATE KEY-----"},
		{"rfc4716", "---- BEGIN SSH2 PUBLIC KEY ----\n" + blob + "\n---- END SSH2 PUBLIC KEY ----"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Parse(tc.in)
			if err == nil {
				t.Fatalf("Parse accepted %q as %q", tc.in, got)
			}
			if !errors.Is(err, ErrInvalid) {
				t.Errorf("error %v does not wrap ErrInvalid", err)
			}
			if got != "" {
				t.Errorf("returned %q with an error", got)
			}
		})
	}
}

func TestParseSizeBoundary(t *testing.T) {
	edPub, _, _ := ed25519.GenerateKey(rand.Reader)
	ed := line(t, edPub, " ")
	ok := ed + strings.Repeat("a", MaxLen-len(ed))
	if len(ok) != MaxLen {
		t.Fatalf("setup: %d", len(ok))
	}
	if _, err := Parse(ok); err != nil {
		t.Errorf("exactly MaxLen rejected: %v", err)
	}
	if _, err := Parse(ok + "a"); err == nil {
		t.Error("MaxLen+1 accepted")
	}
}

func TestParseRSABoundary(t *testing.T) {
	if _, err := Parse(line(t, rsaKey(t, 3071), "")); err == nil {
		t.Error("3071-bit rsa accepted")
	}
}

// Real keys that x/crypto parses, refused only by the type allowlist.
func TestParseRejectsTypesOutsideTheAllowlist(t *testing.T) {
	var params dsa.Parameters
	if err := dsa.GenerateParameters(&params, rand.Reader, dsa.L1024N160); err != nil {
		t.Fatal(err)
	}
	priv := &dsa.PrivateKey{PublicKey: dsa.PublicKey{Parameters: params}}
	if err := dsa.GenerateKey(priv, rand.Reader); err != nil {
		t.Fatal(err)
	}
	_, edPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(edPriv)
	if err != nil {
		t.Fatal(err)
	}
	cert := &ssh.Certificate{Key: signer.PublicKey(), CertType: ssh.UserCert, ValidBefore: ssh.CertTimeInfinity}
	if err := cert.SignCert(rand.Reader, signer); err != nil {
		t.Fatal(err)
	}
	cases := map[string]string{
		"dsa":         line(t, &priv.PublicKey, ""),
		"certificate": strings.TrimSpace(string(ssh.MarshalAuthorizedKey(cert))),
	}
	for name, in := range cases {
		t.Run(name, func(t *testing.T) {
			if _, _, _, _, err := ssh.ParseAuthorizedKey([]byte(in)); err != nil {
				t.Fatalf("fixture must parse so only the allowlist refuses it: %v", err)
			}
			if _, err := Parse(in); !errors.Is(err, ErrInvalid) {
				t.Fatalf("Parse = %v, want ErrInvalid", err)
			}
		})
	}
}
