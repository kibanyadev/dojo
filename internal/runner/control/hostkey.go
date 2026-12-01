// Package control runs scripts as root on a machine over the control SSH (technical design 3.11).
package control

import (
	"crypto/ed25519"
	"crypto/hkdf"
	"crypto/sha256"
	"errors"
	"fmt"

	"golang.org/x/crypto/ssh"
)

// SeedSize is the length in bytes of the runner's host-key seed.
const SeedSize = 32

const hostKeyInfo = "dojo machine ssh host key v1:"

// DeriveHostKey returns the Ed25519 host key of a machine (R12): HKDF-SHA256 over the runner seed, with the
// machine id in the info string, expanded to the 32-byte Ed25519 seed. The same inputs always give the same
// key, and different ids give unrelated keys.
func DeriveHostKey(seed []byte, machineID string) (ed25519.PrivateKey, error) {
	if len(seed) != SeedSize {
		return nil, fmt.Errorf("control: host seed is %d bytes, want %d", len(seed), SeedSize)
	}
	if machineID == "" {
		return nil, errors.New("control: empty machine id")
	}
	k, err := hkdf.Key(sha256.New, seed, nil, hostKeyInfo+machineID, ed25519.SeedSize)
	if err != nil {
		return nil, fmt.Errorf("control: derive host key: %w", err)
	}
	return ed25519.NewKeyFromSeed(k), nil
}

// HostKeyPEM returns the derived key in the OpenSSH private-key format sshd reads (the uploaded host_ed25519).
func HostKeyPEM(key ed25519.PrivateKey) ([]byte, error) {
	blk, err := ssh.MarshalPrivateKey(key, "")
	if err != nil {
		return nil, fmt.Errorf("control: marshal host key: %w", err)
	}
	return pemEncode(blk), nil
}
