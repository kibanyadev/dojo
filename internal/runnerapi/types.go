// Package runnerapi holds what the Dojo API and the runner share on the wire: the mTLS material
// (technical design 3.11) and the TLS configs built from it.
package runnerapi

import "time"

const (
	// ClientName is the only client certificate name the runner accepts.
	ClientName = "dojo-api"
	// ServerName is the name the API verifies the runner against.
	ServerName = "runner"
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

// Result says what Generate did.
type Result struct {
	Wrote        bool // anything was written
	Renewed      bool // the CA and certificates replaced an earlier set: restart api and runner
	SecretsReset bool // the control key or host seed was regenerated over an earlier set: recreate machines
}
