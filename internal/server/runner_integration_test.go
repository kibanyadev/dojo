//go:build integration

package server_test

import (
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// The API reaches the runner over mutual TLS at start through the adapter and logs it.
func TestAPIReachesTheRunnerOverMutualTLS(t *testing.T) {
	project := composeProject(t)
	ids, err := exec.Command("docker", "ps", "-q", "--filter", "label=com.docker.compose.project="+project,
		"--filter", "label=com.docker.compose.service=api").Output()
	id := strings.TrimSpace(string(ids))
	if err != nil || id == "" {
		t.Fatalf("find api container: %v %q", err, ids)
	}
	deadline := time.Now().Add(75 * time.Second)
	for {
		out, err := exec.Command("docker", "logs", id).CombinedOutput()
		if err != nil {
			t.Fatalf("docker logs: %v", err)
		}
		if strings.Contains(string(out), "runner health ok") && strings.Contains(string(out), "scope="+project) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no \"runner health ok\" for scope %s in the API log:\n%s", project, out)
		}
		time.Sleep(time.Second)
	}
}

func composeProject(t *testing.T) string {
	t.Helper()
	p := os.Getenv("DOJO_COMPOSE_PROJECT")
	if p == "" {
		t.Fatal("DOJO_COMPOSE_PROJECT is not set: run `make test-integration`")
	}
	return p
}

func TestMeHostedOpenFollowsTheFlag(t *testing.T) {
	setFlag := func(v string) {
		asOwner(t, "UPDATE system_flags SET value = '"+v+"'::jsonb WHERE key = 'hosted_labs_open'")
	}
	setFlag("false")
	t.Cleanup(func() { setFlag("false") })
	ada := signedInAda(t)
	for _, step := range []struct {
		flag string
		want bool
	}{{"false", false}, {"true", true}, {"false", false}} {
		setFlag(step.flag)
		if code, me := ada.me(); code != 200 || me["hosted_open"] != step.want {
			t.Fatalf("flag %s: %d hosted_open=%v", step.flag, code, me["hosted_open"])
		}
	}
}
