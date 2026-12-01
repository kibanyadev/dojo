// Package sshkey validates the learner's SSH public key (design 3.11). The API and the runner
// both call Parse, so a key is accepted or refused the same way on both sides.
package sshkey

import (
	"crypto/rsa"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"golang.org/x/crypto/ssh"
)

// MaxLen is the longest input accepted, in bytes; it matches the CHECK on cli_tokens.ssh_public_key.
const MaxLen = 16384

// MinRSABits is the smallest ssh-rsa modulus accepted.
const MinRSABits = 3072

// ErrInvalid wraps every refusal; the message says why and never echoes the input.
var ErrInvalid = errors.New("invalid ssh public key")

var allowedTypes = map[string]bool{
	ssh.KeyAlgoED25519:    true,
	ssh.KeyAlgoSKED25519:  true,
	ssh.KeyAlgoECDSA256:   true,
	ssh.KeyAlgoECDSA384:   true,
	ssh.KeyAlgoECDSA521:   true,
	ssh.KeyAlgoSKECDSA256: true,
	ssh.KeyAlgoRSA:        true,
}

func invalid(why string) error { return fmt.Errorf("%w: %s", ErrInvalid, why) }

// Parse validates one OpenSSH public key line and returns it normalized as "<type> <base64>",
// re-marshaled from the parsed key, with no comment, options or line ending.
func Parse(s string) (string, error) {
	if len(s) > MaxLen {
		return "", invalid("too long")
	}
	if !utf8.ValidString(s) {
		return "", invalid("not valid UTF-8")
	}
	s = strings.TrimSuffix(strings.TrimSuffix(s, "\n"), "\r")
	s = strings.Trim(s, " ")
	if s == "" {
		return "", invalid("empty")
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) {
			if r == '\n' || r == '\r' {
				return "", invalid("must be a single line")
			}
			return "", invalid("control character")
		}
	}

	key, _, options, rest, err := ssh.ParseAuthorizedKey([]byte(s))
	if err != nil {
		return "", invalid("not an OpenSSH public key line")
	}
	if len(options) > 0 {
		return "", invalid("options are not allowed")
	}
	if len(strings.TrimSpace(string(rest))) > 0 {
		return "", invalid("trailing data")
	}
	if !allowedTypes[key.Type()] {
		return "", invalid("key type not allowed")
	}
	if key.Type() == ssh.KeyAlgoRSA {
		ck, ok := key.(ssh.CryptoPublicKey)
		if !ok {
			return "", invalid("unreadable rsa key")
		}
		pub, ok := ck.CryptoPublicKey().(*rsa.PublicKey)
		if !ok || pub.N.BitLen() < MinRSABits {
			return "", invalid("rsa key under 3072 bits")
		}
	}
	return key.Type() + " " + marshalBlob(key), nil
}

func marshalBlob(key ssh.PublicKey) string {
	line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
	return strings.Fields(line)[1]
}
