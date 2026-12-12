package runnerapi

import "time"

// Health is the answer of GET /v1/health.
type Health struct {
	Backend       string     `json:"backend"`
	Scope         string     `json:"scope"`
	CertExpiresAt *time.Time `json:"cert_expires_at,omitempty"`
	// GatewayHostKey is the SSH gateway's public host key in authorized-keys form (R28).
	GatewayHostKey string `json:"gateway_host_key,omitempty"`
}

// Machine is one entry of GET /v1/machines.
type Machine struct {
	ID         string    `json:"id"`
	InstanceID string    `json:"instance_id"`
	Kind       string    `json:"kind"`
	CreatedAt  time.Time `json:"created_at"`
}

// Session is one machine's activity in GET /v1/sessions (technical design 3.12).
type Session struct {
	ID             string    `json:"id"`
	Sessions       int       `json:"sessions"` // open now
	FirstSessionAt time.Time `json:"first_session_at"`
	LastActivityAt time.Time `json:"last_activity_at"`
}

// Instance is the answer of PUT /v1/machines/{id}.
type Instance struct {
	ID         string    `json:"id"`
	InstanceID string    `json:"instance_id"`
	PrivateIP  string    `json:"private_ip"`
	CreatedAt  time.Time `json:"created_at"`
}

// Owner is the body of POST /v1/machines/{id}/assign.
type Owner struct {
	LearnerID string `json:"learner_id"`
	// Exactly one of ItemID (a lab) and AttemptID (an exam machine, R51) is set; the runner refuses both or neither.
	ItemID    string `json:"item_id,omitempty"`
	AttemptID string `json:"attempt_id,omitempty"`
}

// ExecResult is the answer of POST /v1/machines/{id}/setup. Output is the last 16 KiB, never parsed.
type ExecResult struct {
	ExitCode   int    `json:"exit_code"`
	Output     string `json:"output"`
	DurationMS int64  `json:"duration_ms"`
}

// Disk is a detached exam disk (3.14, R72): ID is the machine's runner_id.
type Disk struct {
	ID         string    `json:"id"`
	DetachedAt time.Time `json:"detached_at"`
}

// Detached is the answer of POST /v1/machines/{id}/detach.
type Detached struct {
	Disk Disk `json:"disk"`
}
