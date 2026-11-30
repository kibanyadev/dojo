// Package runnerapi holds what the Dojo API and the runner share on the wire: the mTLS material
// (technical design 3.11) and the TLS configs built from it.
package runnerapi

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"math/big"
	"os"
	"path/filepath"
	"time"
)

const (
	// ClientName is the only client certificate name the runner accepts.
	ClientName = "dojo-api"
	// ServerName is the name the API verifies the runner against.
	ServerName = "runner"

	validity       = 90 * 24 * time.Hour
	renewThreshold = 7 * 24 * time.Hour
)

// CertOptions says where Generate writes and who owns what.
type CertOptions struct {
	APIDir    string // runner-tls-api volume: ca.pem, api.pem, api-key.pem
	RunnerDir string // runner-secrets volume: ca.pem, runner.pem, runner-key.pem, control_ed25519, host-seed
	APIUID    int
	RunnerUID int
	Chown     func(path string, uid, gid int) error // os.Chown in production, a fake in tests
	Now       time.Time
}

type certFile struct {
	dir, name string
	mode      fs.FileMode
	owner     int
	data      []byte
}

// Result says what Generate did.
type Result struct {
	Wrote        bool // anything was written
	Renewed      bool // the CA and certificates replaced an earlier set: restart api and runner
	SecretsReset bool // the control key or host seed was regenerated over an earlier set: recreate machines
}

// Generate makes the CA and both certificates, and the control key and host seed once. It keeps
// everything valid for more than 7 days. A renewal replaces only the CA and certificates; the
// control key and host seed stay while they parse (they pin running machines). The CA key lives
// only in memory. Every run also sweeps leftover temp files and repairs mode and owner drift.
func Generate(o CertOptions) (Result, error) {
	var res Result
	if o.Now.IsZero() {
		o.Now = time.Now()
	}
	for _, d := range []string{o.APIDir, o.RunnerDir} {
		if err := sweep(d); err != nil {
			return res, err
		}
	}
	st := inspect(o)
	if st.certsOK && st.ctlOK && st.seedOK {
		return res, repair(o)
	}
	files, err := build(o, !st.certsOK, !st.ctlOK, !st.seedOK)
	if err != nil {
		return res, err
	}
	// Machines exist only after an earlier complete run: warn when a secret is bad and anything
	// else of that run is still good. A first run that died before the secrets stays quiet.
	res = Result{Wrote: true, Renewed: st.exists && !st.certsOK,
		SecretsReset: (!st.ctlOK || !st.seedOK) && (st.certsOK || st.ctlOK || st.seedOK)}
	for _, d := range []string{o.APIDir, o.RunnerDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return Result{}, err
		}
		if err := os.Chmod(d, 0o700); err != nil { //nolint:gosec // a directory needs the x bit
			return Result{}, err
		}
	}
	for _, f := range files {
		if err := writeFile(f, o.Chown); err != nil {
			return Result{}, err
		}
	}
	return res, repair(o)
}

// sweep removes temp files a crashed run left behind.
func sweep(dir string) error {
	left, _ := filepath.Glob(filepath.Join(dir, ".new-*"))
	if len(left) == 0 {
		return nil
	}
	if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // a directory needs the x bit
		return err
	}
	for _, f := range left {
		if err := os.Remove(f); err != nil {
			return err
		}
	}
	return nil
}

// repair puts every present file back to its mode and owner and seals the directories.
func repair(o CertOptions) error {
	for _, d := range []struct {
		dir   string
		owner int
		files map[string]fs.FileMode
	}{
		{o.APIDir, o.APIUID, map[string]fs.FileMode{"ca.pem": 0o444, "api.pem": 0o444, "api-key.pem": 0o400}},
		{o.RunnerDir, o.RunnerUID, map[string]fs.FileMode{"ca.pem": 0o444, "runner.pem": 0o444,
			"runner-key.pem": 0o400, "control_ed25519": 0o400, "host-seed": 0o400}},
	} {
		if _, err := os.Stat(d.dir); err != nil {
			continue
		}
		for n, m := range d.files {
			p := filepath.Join(d.dir, n)
			if _, err := os.Stat(p); err != nil {
				continue
			}
			if err := os.Chmod(p, m); err != nil {
				return err
			}
			if err := o.Chown(p, d.owner, d.owner); err != nil {
				return err
			}
		}
		if err := o.Chown(d.dir, d.owner, d.owner); err != nil {
			return err
		}
		if err := os.Chmod(d.dir, 0o500); err != nil { //nolint:gosec // a directory needs the x bit
			return err
		}
	}
	return nil
}

// build makes the files to write; the secrets come first, so a run that dies midway never leaves
// certificates without the secrets that pin machines.
func build(o CertOptions, newCerts, newCtl, newSeed bool) ([]certFile, error) {
	var out []certFile
	if newSeed {
		seed := make([]byte, 32)
		if _, err := rand.Read(seed); err != nil {
			return nil, err
		}
		out = append(out, certFile{o.RunnerDir, "host-seed", 0o400, o.RunnerUID, seed})
	}
	if newCtl {
		_, ctlPriv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return nil, err
		}
		der, err := x509.MarshalPKCS8PrivateKey(ctlPriv)
		if err != nil {
			return nil, err
		}
		out = append(out, certFile{o.RunnerDir, "control_ed25519", 0o400, o.RunnerUID, pemBlock("PRIVATE KEY", der)})
	}
	if newCerts {
		certs, err := buildCerts(o)
		if err != nil {
			return nil, err
		}
		out = append(out, certs...)
	}
	return out, nil
}

func buildCerts(o CertOptions) ([]certFile, error) {
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	ca := &x509.Certificate{
		SerialNumber: serial(), Subject: pkix.Name{CommonName: "dojo-runner-ca"},
		NotBefore: o.Now.Add(-5 * time.Minute), NotAfter: o.Now.Add(validity),
		IsCA: true, BasicConstraintsValid: true, MaxPathLenZero: true,
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if err != nil {
		return nil, err
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		return nil, err
	}
	srvPEM, srvKey, err := issue(caCert, caKey, pkix.Name{CommonName: "dojo-runner"}, []string{ServerName}, x509.ExtKeyUsageServerAuth, o.Now)
	if err != nil {
		return nil, err
	}
	cliPEM, cliKey, err := issue(caCert, caKey, pkix.Name{CommonName: ClientName}, nil, x509.ExtKeyUsageClientAuth, o.Now)
	if err != nil {
		return nil, err
	}
	caPEM := pemBlock("CERTIFICATE", caDER)
	return []certFile{
		{o.APIDir, "ca.pem", 0o444, o.APIUID, caPEM},
		{o.APIDir, "api.pem", 0o444, o.APIUID, cliPEM},
		{o.APIDir, "api-key.pem", 0o400, o.APIUID, srvKeyPEM(cliKey)},
		{o.RunnerDir, "ca.pem", 0o444, o.RunnerUID, caPEM},
		{o.RunnerDir, "runner.pem", 0o444, o.RunnerUID, srvPEM},
		{o.RunnerDir, "runner-key.pem", 0o400, o.RunnerUID, srvKeyPEM(srvKey)},
	}, nil
}

func issue(ca *x509.Certificate, caKey *ecdsa.PrivateKey, subj pkix.Name, dns []string, eku x509.ExtKeyUsage, now time.Time) (certPEM []byte, key *ecdsa.PrivateKey, err error) {
	key, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	tpl := &x509.Certificate{
		SerialNumber: serial(), Subject: subj, DNSNames: dns,
		NotBefore: now.Add(-5 * time.Minute), NotAfter: now.Add(validity),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{eku}, BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, ca, &key.PublicKey, caKey)
	if err != nil {
		return nil, nil, err
	}
	return pemBlock("CERTIFICATE", der), key, nil
}

func serial() *big.Int {
	n, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		panic(err) // crypto/rand failing is unrecoverable
	}
	return n.Add(n, big.NewInt(1))
}

func pemBlock(typ string, der []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der})
}

func srvKeyPEM(k *ecdsa.PrivateKey) []byte {
	der, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		panic(err) // a freshly generated P-256 key always marshals
	}
	return pemBlock("PRIVATE KEY", der)
}

// writeFile replaces the file atomically: temp file, mode, owner, then rename.
func writeFile(f certFile, chown func(string, int, int) error) error {
	tmp, err := os.CreateTemp(f.dir, ".new-")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer func() { _ = os.Remove(name) }()
	if _, err := tmp.Write(f.data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(name, f.mode); err != nil {
		return err
	}
	if err := chown(name, f.owner, f.owner); err != nil {
		return err
	}
	return os.Rename(name, filepath.Join(f.dir, f.name))
}

type state struct{ exists, certsOK, ctlOK, seedOK bool }

// inspect reports what can stay: the certificates (one CA in both volumes, each leaf chained and
// matching its key, none expiring within 7 days, the CA included), the control key and the seed.
func inspect(o CertOptions) state {
	var st state
	names := map[string][]string{o.APIDir: {"ca.pem", "api.pem", "api-key.pem"},
		o.RunnerDir: {"ca.pem", "runner.pem", "runner-key.pem", "control_ed25519", "host-seed"}}
	for dir, list := range names {
		for _, n := range list {
			if _, err := os.Stat(filepath.Join(dir, n)); err == nil {
				st.exists = true
			}
		}
	}
	if !st.exists {
		return st
	}
	read := func(dir, n string) []byte { b, _ := os.ReadFile(filepath.Join(dir, n)); return b } //nolint:gosec // operator-given directory, fixed names
	_, err := parseEd25519(read(o.RunnerDir, "control_ed25519"))
	st.ctlOK = err == nil
	st.seedOK = len(read(o.RunnerDir, "host-seed")) == 32
	apiCA := read(o.APIDir, "ca.pem")
	if len(apiCA) == 0 || !bytes.Equal(apiCA, read(o.RunnerDir, "ca.pem")) {
		return st
	}
	if !pairValid(apiCA, read(o.APIDir, "api.pem"), read(o.APIDir, "api-key.pem"), o.Now, ClientName, x509.ExtKeyUsageClientAuth, "") ||
		!pairValid(apiCA, read(o.RunnerDir, "runner.pem"), read(o.RunnerDir, "runner-key.pem"), o.Now, "dojo-runner", x509.ExtKeyUsageServerAuth, ServerName) {
		return st
	}
	ca, err := parseCert(apiCA)
	st.certsOK = err == nil && ca.NotAfter.Sub(o.Now) > renewThreshold
	return st
}

func pairValid(caPEM, certPEM, keyPEM []byte, now time.Time, cn string, eku x509.ExtKeyUsage, dns string) bool {
	ca, err := parseCert(caPEM)
	if err != nil {
		return false
	}
	cert, err := parseCert(certPEM)
	if err != nil || cert.NotAfter.Sub(now) <= renewThreshold || cert.Subject.CommonName != cn {
		return false
	}
	if dns != "" && cert.VerifyHostname(dns) != nil {
		return false
	}
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	if _, err := cert.Verify(x509.VerifyOptions{Roots: pool, CurrentTime: now, KeyUsages: []x509.ExtKeyUsage{eku}}); err != nil {
		return false
	}
	blk, _ := pem.Decode(keyPEM)
	if blk == nil {
		return false
	}
	k, err := x509.ParsePKCS8PrivateKey(blk.Bytes)
	if err != nil {
		return false
	}
	pub, ok := k.(*ecdsa.PrivateKey)
	return ok && pub.PublicKey.Equal(cert.PublicKey)
}

func parseCert(p []byte) (*x509.Certificate, error) {
	blk, _ := pem.Decode(p)
	if blk == nil {
		return nil, errors.New("no PEM block")
	}
	return x509.ParseCertificate(blk.Bytes)
}

func parseEd25519(p []byte) (ed25519.PrivateKey, error) {
	blk, _ := pem.Decode(p)
	if blk == nil {
		return nil, errors.New("no PEM block")
	}
	k, err := x509.ParsePKCS8PrivateKey(blk.Bytes)
	if err != nil {
		return nil, err
	}
	ek, ok := k.(ed25519.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("control key is %T, not Ed25519", k)
	}
	return ek, nil
}
