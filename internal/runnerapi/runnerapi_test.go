//go:build !windows

package runnerapi

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

type owner struct{ uid, gid int }

type fixture struct {
	o      CertOptions
	owners map[string]owner
}

func newFixture(t *testing.T, now time.Time) *fixture {
	t.Helper()
	root := t.TempDir()
	f := &fixture{owners: map[string]owner{}}
	f.o = CertOptions{APIDir: filepath.Join(root, "api"), RunnerDir: filepath.Join(root, "runner"),
		APIUID: 65532, RunnerUID: 0, Now: now,
		Chown: func(p string, uid, gid int) error { f.owners[p] = owner{uid, gid}; return nil }}
	t.Cleanup(func() { // the dirs end 0500; let TempDir remove them
		_ = os.Chmod(f.o.APIDir, 0o700)
		_ = os.Chmod(f.o.RunnerDir, 0o700)
	})
	return f
}

func (f *fixture) gen(t *testing.T) Result {
	t.Helper()
	r, err := Generate(f.o)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func (f *fixture) read(t *testing.T, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(filepath.Dir(f.o.APIDir), rel))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestFirstRunModesOwnersAndCAKey(t *testing.T) {
	f := newFixture(t, time.Now())
	if r := f.gen(t); r != (Result{Wrote: true}) {
		t.Fatalf("result %+v", r)
	}
	want := map[string]struct {
		mode os.FileMode
		uid  int
	}{
		"api/ca.pem": {0o444, 65532}, "api/api.pem": {0o444, 65532}, "api/api-key.pem": {0o400, 65532},
		"runner/ca.pem": {0o444, 0}, "runner/runner.pem": {0o444, 0}, "runner/runner-key.pem": {0o400, 0},
		"runner/control_ed25519": {0o400, 0}, "runner/host-seed": {0o400, 0},
	}
	root := filepath.Dir(f.o.APIDir)
	var privKeys []any
	for rel, w := range want {
		p := filepath.Join(root, rel)
		st, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != w.mode {
			t.Errorf("%s mode %o, want %o", rel, st.Mode().Perm(), w.mode)
		}
	}
	for _, d := range []string{f.o.APIDir, f.o.RunnerDir} {
		st, _ := os.Stat(d)
		if st.Mode().Perm() != 0o500 {
			t.Errorf("%s mode %o, want 500", d, st.Mode().Perm())
		}
		ents, _ := os.ReadDir(d)
		for _, e := range ents {
			if strings.HasPrefix(e.Name(), ".new-") {
				t.Errorf("leftover temp file %s", e.Name())
			}
			b, _ := os.ReadFile(filepath.Join(d, e.Name()))
			if blk, _ := pem.Decode(b); blk != nil && blk.Type == "PRIVATE KEY" {
				k, err := x509.ParsePKCS8PrivateKey(blk.Bytes)
				if err != nil {
					t.Fatal(err)
				}
				privKeys = append(privKeys, k)
			}
		}
		if d == f.o.APIDir && len(ents) != 3 || d == f.o.RunnerDir && len(ents) != 5 {
			t.Errorf("%s holds %d files", d, len(ents))
		}
	}
	// exactly three private keys on disk (api, runner, control); none may be the CA's
	if len(privKeys) != 3 {
		t.Fatalf("%d private keys on disk, want 3", len(privKeys))
	}
	caPEM, _ := os.ReadFile(filepath.Join(f.o.APIDir, "ca.pem"))
	ca, err := parseCert(caPEM)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range privKeys {
		if ek, ok := k.(*ecdsa.PrivateKey); ok && ek.PublicKey.Equal(ca.PublicKey) {
			t.Fatal("the CA key was written to disk")
		}
	}
	if d := ca.NotAfter.Sub(f.o.Now); d < 89*24*time.Hour || d > 91*24*time.Hour {
		t.Errorf("validity %v", d)
	}
	seed, _ := os.ReadFile(filepath.Join(f.o.RunnerDir, "host-seed"))
	if len(seed) != 32 {
		t.Errorf("host seed is %d bytes", len(seed))
	}
	b, _ := os.ReadFile(filepath.Join(f.o.RunnerDir, "control_ed25519"))
	if _, err := parseEd25519(b); err != nil {
		t.Error(err)
	}
}

func TestOwnersApplied(t *testing.T) {
	f := newFixture(t, time.Now())
	f.o.APIUID, f.o.RunnerUID = 1234, 77
	f.gen(t)
	if o := f.owners[f.o.APIDir]; o != (owner{1234, 1234}) {
		t.Errorf("api dir owner %+v", o)
	}
	if o := f.owners[f.o.RunnerDir]; o != (owner{77, 77}) {
		t.Errorf("runner dir owner %+v", o)
	}
	api, run := 0, 0
	for p, o := range f.owners {
		if strings.HasPrefix(filepath.Base(p), ".new-") {
			continue
		}
		switch filepath.Dir(p) {
		case f.o.APIDir:
			api++
			if o.uid != 1234 {
				t.Errorf("%s owner %+v", p, o)
			}
		case f.o.RunnerDir:
			run++
			if o.uid != 77 {
				t.Errorf("%s owner %+v", p, o)
			}
		}
	}
	if api != 3 || run != 5 {
		t.Errorf("chowned %d api and %d runner files, want 3 and 5", api, run)
	}
}

func TestIdempotenceAndRenewal(t *testing.T) {
	now := time.Now()
	f := newFixture(t, now)
	f.gen(t)
	before, _ := os.ReadFile(filepath.Join(f.o.APIDir, "api.pem"))

	if f.gen(t).Wrote {
		t.Fatal("second run rewrote valid certificates")
	}
	f.o.Now = now.Add(82 * 24 * time.Hour) // 8 days left: still fine
	if f.gen(t).Wrote {
		t.Fatal("renewed with 8 days left")
	}
	if after, _ := os.ReadFile(filepath.Join(f.o.APIDir, "api.pem")); string(after) != string(before) {
		t.Fatal("certificate changed")
	}
	f.o.Now = now.Add(84 * 24 * time.Hour) // 6 days left
	ctl, seed := f.read(t, "runner/control_ed25519"), f.read(t, "runner/host-seed")
	if r := f.gen(t); r != (Result{Wrote: true, Renewed: true}) {
		t.Fatalf("result %+v with 6 days left", r)
	}
	if f.read(t, "runner/control_ed25519") != ctl || f.read(t, "runner/host-seed") != seed {
		t.Fatal("renewal replaced the control key or host seed")
	}
	if after, _ := os.ReadFile(filepath.Join(f.o.APIDir, "api.pem")); string(after) == string(before) {
		t.Fatal("certificate not replaced")
	}
}

func TestSecretsRegeneratedOnlyWhenMissingOrBroken(t *testing.T) {
	tests := []struct {
		name, file string
		corrupt    bool
		certsNew   bool
	}{
		{"seed missing", "runner/host-seed", false, false},
		{"seed short", "runner/host-seed", true, false},
		{"control key unparsable", "runner/control_ed25519", true, false},
		{"api key missing", "api/api-key.pem", false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t, time.Now())
			f.gen(t)
			root := filepath.Dir(f.o.APIDir)
			path := filepath.Join(root, tt.file)
			caBefore := f.read(t, "api/ca.pem")
			ctlBefore, seedBefore := f.read(t, "runner/control_ed25519"), f.read(t, "runner/host-seed")
			_ = os.Chmod(filepath.Dir(path), 0o700)
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if tt.corrupt {
				if err := os.WriteFile(path, []byte("junk"), 0o400); err != nil {
					t.Fatal(err)
				}
			}
			r := f.gen(t)
			if tt.certsNew {
				if r != (Result{Wrote: true, Renewed: true}) || f.read(t, "api/ca.pem") == caBefore {
					t.Fatalf("result %+v, CA replaced %v", r, f.read(t, "api/ca.pem") != caBefore)
				}
				if f.read(t, "runner/control_ed25519") != ctlBefore || f.read(t, "runner/host-seed") != seedBefore {
					t.Error("secrets replaced by a certificate repair")
				}
				return
			}
			if r != (Result{Wrote: true, SecretsReset: true}) || f.read(t, "api/ca.pem") != caBefore {
				t.Fatalf("result %+v, CA kept %v", r, f.read(t, "api/ca.pem") == caBefore)
			}
			if tt.file == "runner/host-seed" && f.read(t, "runner/control_ed25519") != ctlBefore {
				t.Error("control key replaced with the seed")
			}
			if len(f.read(t, "runner/host-seed")) != 32 {
				t.Error("seed not 32 bytes")
			}
		})
	}
}

func TestControlKeyReadsAsSSH(t *testing.T) {
	f := newFixture(t, time.Now())
	f.gen(t)
	signer, err := ssh.ParsePrivateKey([]byte(f.read(t, "runner/control_ed25519")))
	if err != nil {
		t.Fatal(err)
	}
	if got := signer.PublicKey().Type(); got != ssh.KeyAlgoED25519 {
		t.Fatalf("public key type %s", got)
	}
}

// foreignClient mints a client certificate under a CA the server does not trust.
func foreignClient(t *testing.T, cn string) tls.Certificate {
	t.Helper()
	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	ca := &x509.Certificate{SerialNumber: serial(), Subject: pkix.Name{CommonName: "other"}, NotBefore: time.Now().Add(-time.Hour),
		NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	caDER, _ := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	caCert, _ := x509.ParseCertificate(caDER)
	pemb, key, err := issue(caCert, caKey, pkix.Name{CommonName: cn}, nil, x509.ExtKeyUsageClientAuth, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	blk, _ := pem.Decode(pemb)
	return tls.Certificate{Certificate: [][]byte{blk.Bytes}, PrivateKey: key}
}

func TestHandshake(t *testing.T) {
	f := newFixture(t, time.Now())
	f.gen(t)
	srvCfg, exp, err := ServerConfig(filepath.Join(f.o.RunnerDir, "ca.pem"), filepath.Join(f.o.RunnerDir, "runner.pem"), filepath.Join(f.o.RunnerDir, "runner-key.pem"))
	if err != nil {
		t.Fatal(err)
	}
	if exp.Before(f.o.Now.Add(80 * 24 * time.Hour)) {
		t.Errorf("expiry %v", exp)
	}
	cliCfg, _, err := ClientConfig(filepath.Join(f.o.APIDir, "ca.pem"), filepath.Join(f.o.APIDir, "api.pem"), filepath.Join(f.o.APIDir, "api-key.pem"))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") }))
	srv.TLS = srvCfg
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.StartTLS()
	defer srv.Close()

	// httptest's loopback address is not covered by the "runner" name; dial there, verify "runner".
	get := func(cfg *tls.Config) (string, error) {
		c := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: cfg,
			DialContext: func(ctx context.Context, n, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, n, srv.Listener.Addr().String())
			}}}
		resp, err := c.Get("https://runner/")
		if err != nil {
			return "", err
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return string(b), nil
	}
	with := func(mut func(*tls.Config)) *tls.Config { c := cliCfg.Clone(); mut(c); return c }

	if got, err := get(cliCfg); err != nil || got != "ok" {
		t.Fatalf("right client cert: %q, %v", got, err)
	}
	tests := []struct {
		name string
		cfg  *tls.Config
	}{
		{"foreign CA, right name", with(func(c *tls.Config) { c.Certificates = []tls.Certificate{foreignClient(t, "dojo-api")} })},
		{"no client cert", with(func(c *tls.Config) { c.Certificates = nil })},
		{"TLS 1.2", with(func(c *tls.Config) { c.MinVersion, c.MaxVersion = tls.VersionTLS12, tls.VersionTLS12 })},
		{"wrong server name", with(func(c *tls.Config) { c.ServerName = "other" })},
		{"no CA pinned", with(func(c *tls.Config) { c.RootCAs = x509.NewCertPool() })},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got, err := get(tt.cfg); err == nil {
				t.Fatalf("handshake accepted: %q", got)
			}
		})
	}
}

// The CA key is gone, so a right-CA, wrong-name client cannot be minted; the name check is
// exercised directly on the state a verified handshake would hand it.
func TestServerNameCheck(t *testing.T) {
	f := newFixture(t, time.Now())
	f.gen(t)
	srvCfg, _, err := ServerConfig(filepath.Join(f.o.RunnerDir, "ca.pem"), filepath.Join(f.o.RunnerDir, "runner.pem"), filepath.Join(f.o.RunnerDir, "runner-key.pem"))
	if err != nil {
		t.Fatal(err)
	}
	state := func(cn string) tls.ConnectionState {
		return tls.ConnectionState{PeerCertificates: []*x509.Certificate{{Subject: pkix.Name{CommonName: cn}}}}
	}
	if err := srvCfg.VerifyConnection(state("dojo-api")); err != nil {
		t.Errorf("dojo-api refused: %v", err)
	}
	for _, cn := range []string{"dojo-runner", "dojo-api2", "", "DOJO-API"} {
		if err := srvCfg.VerifyConnection(state(cn)); err == nil {
			t.Errorf("name %q accepted", cn)
		}
	}
	if err := srvCfg.VerifyConnection(tls.ConnectionState{}); err == nil {
		t.Error("no peer certificate accepted")
	}
}

func TestConfigsPinTLS13(t *testing.T) {
	f := newFixture(t, time.Now())
	f.gen(t)
	srv, _, err := ServerConfig(filepath.Join(f.o.RunnerDir, "ca.pem"), filepath.Join(f.o.RunnerDir, "runner.pem"), filepath.Join(f.o.RunnerDir, "runner-key.pem"))
	if err != nil {
		t.Fatal(err)
	}
	cli, _, err := ClientConfig(filepath.Join(f.o.APIDir, "ca.pem"), filepath.Join(f.o.APIDir, "api.pem"), filepath.Join(f.o.APIDir, "api-key.pem"))
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]*tls.Config{"server": srv, "client": cli} {
		if c.MinVersion != tls.VersionTLS13 || c.MaxVersion != tls.VersionTLS13 {
			t.Errorf("%s config min %x max %x", name, c.MinVersion, c.MaxVersion)
		}
	}
}

func TestBackdate(t *testing.T) {
	f := newFixture(t, time.Now())
	f.gen(t)
	for _, rel := range []string{"api/ca.pem", "api/api.pem", "runner/runner.pem"} {
		c, err := parseCert([]byte(f.read(t, rel)))
		if err != nil {
			t.Fatal(err)
		}
		if c.NotBefore.After(f.o.Now.Add(-4 * time.Minute)) {
			t.Errorf("%s NotBefore %v is not backdated", rel, c.NotBefore)
		}
	}
}

// spec describes a hand-built set of files: the CA key is gone after a real run, so the guard
// tests build their own, one flaw at a time, and expect Generate to repair exactly that.
type spec struct {
	caLife          time.Duration // 0 = 90 days
	apiEKUServer    bool
	apiCNName       string
	srvSAN          string
	apiKeyMismatch  bool
	foreignAPILeaf  bool
	runnerCADiffers bool
	seedLen         int
	skipCtl         bool
}

func (f *fixture) makeSet(t *testing.T, sp spec) {
	t.Helper()
	if sp.caLife == 0 {
		sp.caLife = validity
	}
	if sp.apiCNName == "" {
		sp.apiCNName = ClientName
	}
	if sp.srvSAN == "" {
		sp.srvSAN = ServerName
	}
	if sp.seedLen == 0 {
		sp.seedLen = 32
	}
	mkCA := func(life time.Duration) (*x509.Certificate, *ecdsa.PrivateKey, []byte) {
		k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		tpl := &x509.Certificate{SerialNumber: serial(), Subject: pkix.Name{CommonName: "ca"}, NotBefore: f.o.Now.Add(-5 * time.Minute),
			NotAfter: f.o.Now.Add(life), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
		der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &k.PublicKey, k)
		if err != nil {
			t.Fatal(err)
		}
		c, _ := x509.ParseCertificate(der)
		return c, k, pemBlock("CERTIFICATE", der)
	}
	ca, caKey, caPEM := mkCA(sp.caLife)
	_, otherKey, otherPEM := mkCA(validity)
	otherCA, _ := parseCert(otherPEM)
	apiEKU := x509.ExtKeyUsageClientAuth
	if sp.apiEKUServer {
		apiEKU = x509.ExtKeyUsageServerAuth
	}
	signer, signerCert := caKey, ca
	if sp.foreignAPILeaf {
		signer, signerCert = otherKey, otherCA
	}
	apiPEM, apiKey, err := issue(signerCert, signer, pkix.Name{CommonName: sp.apiCNName}, nil, apiEKU, f.o.Now)
	if err != nil {
		t.Fatal(err)
	}
	srvPEM, srvKey, err := issue(ca, caKey, pkix.Name{CommonName: "dojo-runner"}, []string{sp.srvSAN}, x509.ExtKeyUsageServerAuth, f.o.Now)
	if err != nil {
		t.Fatal(err)
	}
	keyOf := func(k *ecdsa.PrivateKey) []byte { return srvKeyPEM(k) }
	apiKeyPEM := keyOf(apiKey)
	if sp.apiKeyMismatch {
		other, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		apiKeyPEM = keyOf(other)
	}
	_, ctl, _ := ed25519.GenerateKey(rand.Reader)
	ctlDER, _ := x509.MarshalPKCS8PrivateKey(ctl)
	runCA := caPEM
	if sp.runnerCADiffers {
		runCA = otherPEM
	}
	files := map[string][]byte{"api/ca.pem": caPEM, "api/api.pem": apiPEM, "api/api-key.pem": apiKeyPEM,
		"runner/ca.pem": runCA, "runner/runner.pem": srvPEM, "runner/runner-key.pem": keyOf(srvKey),
		"runner/host-seed": make([]byte, sp.seedLen)}
	if !sp.skipCtl {
		files["runner/control_ed25519"] = pemBlock("PRIVATE KEY", ctlDER)
	}
	root := filepath.Dir(f.o.APIDir)
	for _, d := range []string{"api", "runner"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for rel, b := range files {
		if err := os.WriteFile(filepath.Join(root, rel), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestIdempotenceGuards(t *testing.T) {
	tests := []struct {
		name string
		sp   spec
		want Result
	}{
		{"baseline set is kept", spec{}, Result{}},
		{"seed of 33 bytes", spec{seedLen: 33}, Result{Wrote: true, SecretsReset: true}},
		{"seed of 16 bytes", spec{seedLen: 16}, Result{Wrote: true, SecretsReset: true}},
		{"key not matching its cert", spec{apiKeyMismatch: true}, Result{Wrote: true, Renewed: true}},
		{"leaf from a foreign CA", spec{foreignAPILeaf: true}, Result{Wrote: true, Renewed: true}},
		{"api CA differs from runner CA", spec{runnerCADiffers: true}, Result{Wrote: true, Renewed: true}},
		{"only the CA near expiry", spec{caLife: 3 * 24 * time.Hour}, Result{Wrote: true, Renewed: true}},
		{"client cert with server EKU", spec{apiEKUServer: true}, Result{Wrote: true, Renewed: true}},
		{"client cert with another CN", spec{apiCNName: "dojo-other"}, Result{Wrote: true, Renewed: true}},
		{"server cert without the runner SAN", spec{srvSAN: "other"}, Result{Wrote: true, Renewed: true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t, time.Now())
			f.makeSet(t, tt.sp)
			if got := f.gen(t); got != tt.want {
				t.Fatalf("result %+v, want %+v", got, tt.want)
			}
			if got := f.gen(t); got != (Result{}) {
				t.Fatalf("second run %+v, want nothing to do", got)
			}
		})
	}
}

func TestSweepsLeftoverTempFiles(t *testing.T) {
	f := newFixture(t, time.Now())
	f.gen(t)
	for _, d := range []string{f.o.APIDir, f.o.RunnerDir} {
		_ = os.Chmod(d, 0o700)
		if err := os.WriteFile(filepath.Join(d, ".new-123"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		_ = os.Chmod(d, 0o500)
	}
	if r := f.gen(t); r != (Result{}) {
		t.Fatalf("result %+v", r)
	}
	for _, d := range []string{f.o.APIDir, f.o.RunnerDir} {
		ents, _ := os.ReadDir(d)
		for _, e := range ents {
			if strings.HasPrefix(e.Name(), ".new-") {
				t.Errorf("%s kept in %s", e.Name(), d)
			}
		}
		if st, _ := os.Stat(d); st.Mode().Perm() != 0o500 {
			t.Errorf("%s mode %o after sweep", d, st.Mode().Perm())
		}
	}
}

func TestSecretsWarningRule(t *testing.T) {
	t.Run("first run that died before the secrets stays quiet", func(t *testing.T) {
		f := newFixture(t, time.Now())
		_ = os.MkdirAll(f.o.APIDir, 0o700)
		if err := os.WriteFile(filepath.Join(f.o.APIDir, "ca.pem"), []byte("partial"), 0o600); err != nil {
			t.Fatal(err)
		}
		if r := f.gen(t); r.SecretsReset || !r.Wrote {
			t.Fatalf("result %+v", r)
		}
	})
	t.Run("a lost secret after a complete run warns", func(t *testing.T) {
		f := newFixture(t, time.Now())
		f.makeSet(t, spec{skipCtl: true})
		if r := f.gen(t); !r.SecretsReset {
			t.Fatalf("result %+v", r)
		}
	})
	t.Run("both secrets lost, certificates gone too, stays quiet", func(t *testing.T) {
		f := newFixture(t, time.Now())
		f.makeSet(t, spec{skipCtl: true, seedLen: 1, apiKeyMismatch: true})
		if r := f.gen(t); r.SecretsReset {
			t.Fatalf("result %+v", r)
		}
	})
}

func TestRepairsModeAndOwnerDrift(t *testing.T) {
	f := newFixture(t, time.Now())
	f.gen(t)
	key := filepath.Join(f.o.APIDir, "api-key.pem")
	_ = os.Chmod(f.o.APIDir, 0o700)
	if err := os.Chmod(key, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(f.o.RunnerDir, 0o755); err != nil {
		t.Fatal(err)
	}
	f.owners = map[string]owner{}
	if r := f.gen(t); r != (Result{}) {
		t.Fatalf("result %+v", r)
	}
	if st, _ := os.Stat(key); st.Mode().Perm() != 0o400 {
		t.Errorf("key mode %o", st.Mode().Perm())
	}
	for _, d := range []string{f.o.APIDir, f.o.RunnerDir} {
		if st, _ := os.Stat(d); st.Mode().Perm() != 0o500 {
			t.Errorf("%s mode %o", d, st.Mode().Perm())
		}
	}
	if o := f.owners[key]; o != (owner{65532, 65532}) {
		t.Errorf("key owner %+v", o)
	}
	if o := f.owners[f.o.RunnerDir]; o != (owner{0, 0}) {
		t.Errorf("runner dir owner %+v", o)
	}
}
