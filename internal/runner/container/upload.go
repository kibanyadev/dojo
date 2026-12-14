package container

import (
	"archive/tar"
	"bytes"
	"crypto/ed25519"
	"fmt"

	"golang.org/x/crypto/ssh"

	"github.com/kibanyadev/dojo/internal/runner/control"
)

// labDir is where sshd reads its host key and authorized keys (the lab image's dojo.conf).
const labDir = "/usr/local/lib/dojo"

type keyFile struct {
	name string
	mode int64
	data []byte
}

// labTar builds the archive uploaded into labDir before the machine starts.
func labTar(host ed25519.PrivateKey, controlPub ssh.PublicKey) ([]byte, error) {
	pem, err := control.HostKeyPEM(host)
	if err != nil {
		return nil, err
	}
	return keysTar(keyFile{"host_ed25519", 0o600, pem}, keyFile{"control.pub", 0o644, ssh.MarshalAuthorizedKey(controlPub)}, keyFile{"learner.pub", 0o644, nil})
}

// checkerTar builds a checker's keys: its derived host key and the control key restricted to dojo-check (R73).
func checkerTar(host ed25519.PrivateKey, controlPub ssh.PublicKey) ([]byte, error) {
	pem, err := control.HostKeyPEM(host)
	if err != nil {
		return nil, err
	}
	return keysTar(keyFile{"host_ed25519", 0o600, pem}, keyFile{"control.pub", 0o644, control.CheckerKeyLine(controlPub)})
}

// keysTar writes every entry owned by 0:0, because sshd's StrictModes refuses keys that root does not own; the
// directory itself stays as the image made it.
func keysTar(files ...keyFile) ([]byte, error) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, f := range files {
		if err := tw.WriteHeader(&tar.Header{Name: f.name, Mode: f.mode, Size: int64(len(f.data)), Typeflag: tar.TypeReg, Uid: 0, Gid: 0}); err != nil {
			return nil, err
		}
		if _, err := tw.Write(f.data); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, fmt.Errorf("container: build upload: %w", err)
	}
	return buf.Bytes(), nil
}
