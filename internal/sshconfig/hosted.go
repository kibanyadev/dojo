package sshconfig

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/kibanyadev/dojo/internal/sshkey"
)

// KnownHostsName is the dojo-owned known-hosts file beside dojo_config; it pins the gateway (R28).
const KnownHostsName = "dojo_known_hosts"

// Gateway is the ssh block of a hosted lab, as the API sent it. Nothing in it is trusted until Validate.
type Gateway struct {
	Host    string `json:"host"`
	Port    int    `json:"port"`
	User    string `json:"user"`
	HostKey string `json:"host_key"`
}

// Endpoint is the public part of a gateway: where to dial and the host key to expect. Nothing secret.
type Endpoint struct {
	Host    string `json:"host"`
	Port    int    `json:"port"`
	HostKey string `json:"host_key"`
}

var (
	hostRE = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?$`)
	userRE = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

// Validate refuses anything that is not a plain host name or IPv4 address, a port, the lab's UUID and
// one ssh-ed25519 key, so no value can become an ssh option or a known_hosts line of its own.
func (g Gateway) Validate() error {
	if err := (Endpoint{g.Host, g.Port, g.HostKey}).validateAddr(); err != nil {
		return err
	}
	if !userRE.MatchString(g.User) {
		return errors.New("the gateway user is not a lab id")
	}
	return (Endpoint{g.Host, g.Port, g.HostKey}).validateKey()
}

// Validate applies Gateway.Validate's rules to the address and key.
func (e Endpoint) Validate() error {
	if err := e.validateAddr(); err != nil {
		return err
	}
	return e.validateKey()
}

func (e Endpoint) validateAddr() error {
	switch {
	case !hostRE.MatchString(e.Host):
		return errors.New("the gateway host is not a plain host name")
	case e.Port < 1 || e.Port > 65535:
		return errors.New("the gateway port is out of range")
	}
	return nil
}

func (e Endpoint) validateKey() error {
	key, err := sshkey.Parse(e.HostKey)
	if err != nil || !strings.HasPrefix(key, "ssh-ed25519 ") || key != e.HostKey {
		return errors.New("the gateway host key is not a plain ssh-ed25519 key")
	}
	return nil
}

// knownHostsLine is the one pinned line; OpenSSH writes a non-default port as [host]:port.
func (g Gateway) knownHostsLine() string {
	host := g.Host
	if g.Port != 22 {
		host = fmt.Sprintf("[%s]:%d", g.Host, g.Port)
	}
	return host + " " + g.HostKey + "\n"
}

// WriteKnownHosts pins the gateway host key in dir/dojo_known_hosts (0600 on Unix), replacing the file.
func WriteKnownHosts(dir string, g Gateway) error {
	if err := g.Validate(); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return writeAtomic(filepath.Join(dir, KnownHostsName), []byte(g.knownHostsLine()))
}

// OptPath turns a file path into a value that is safe inside an ssh option or config line: forward
// slashes (Windows OpenSSH reads them), quoted, and refused when ssh would expand or split it.
func OptPath(p string) (string, error) {
	if strings.ContainsAny(p, "\"\r\n%") || strings.Contains(p, "${") {
		return "", fmt.Errorf("the path %q has a quote, line break, %% or ${ in it, which ssh would misread", p)
	}
	return `"` + filepath.ToSlash(p) + `"`, nil
}

// HostedBlock is the "Host dojo" entry of a hosted lab (design 3.12).
func HostedBlock(g Gateway, identity, dir string) (string, error) {
	return hostBlock("dojo", "dojo start and dojo ssh", g, identity, dir)
}

// ExamBlock is the "Host exam" entry of an exam machine (design 3.13).
func ExamBlock(g Gateway, identity, dir string) (string, error) {
	return hostBlock("exam", "dojo exam", g, identity, dir)
}

func hostBlock(alias, rewrittenBy string, g Gateway, identity, dir string) (string, error) {
	id, err := OptPath(identity)
	if err != nil {
		return "", err
	}
	kh, err := OptPath(filepath.Join(dir, KnownHostsName))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("# Managed by dojo: rewritten on every %s.\nHost %s\n  HostName %s\n  Port %d\n  User %s\n  IdentityFile %s\n  IdentitiesOnly yes\n  UserKnownHostsFile %s\n  StrictHostKeyChecking yes\n",
		rewrittenBy, alias, g.Host, g.Port, g.User, id, kh), nil
}
