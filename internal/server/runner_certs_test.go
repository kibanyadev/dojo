//go:build !windows

package server

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kibanyadev/dojo/internal/runnerapi"
)

func TestParseRunnerBuildsTheClientFromGeneratedCerts(t *testing.T) {
	dir := t.TempDir()
	api, rn := filepath.Join(dir, "api"), filepath.Join(dir, "runner")
	t.Cleanup(func() { _ = os.Chmod(api, 0o700); _ = os.Chmod(rn, 0o700) }) // the job leaves them 0500
	noChown := func(string, int, int) error { return nil }
	if _, err := runnerapi.Generate(runnerapi.CertOptions{APIDir: api, RunnerDir: rn, APIUID: os.Getuid(), RunnerUID: os.Getuid(), Chown: noChown, Now: time.Now()}); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"DOJO_ENV": "pro", "DOJO_RUNNER_URL": "https://runner:8443",
		"DOJO_RUNNER_CA": filepath.Join(api, "ca.pem"), "DOJO_RUNNER_CERT": filepath.Join(api, "api.pem"), "DOJO_RUNNER_KEY": filepath.Join(api, "api-key.pem")}
	r, err := ParseRunner(envOf(env))
	if err != nil || r == nil {
		t.Fatalf("%v %v", r, err)
	}
}
