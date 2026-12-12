//go:build integration

package runnerapi

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// These tests run against the integration stack (make test-integration): the real runner behind its
// mTLS listener. The runner sits on its own network with no published port, so each call comes from a
// throwaway container on <project>_runner, with curl from the image the stack already pulled for s3-init.

func project(t *testing.T) string {
	t.Helper()
	p := os.Getenv("DOJO_COMPOSE_PROJECT")
	if p == "" {
		t.Fatal("DOJO_COMPOSE_PROJECT is required (make test-integration sets it)")
	}
	return p
}

func docker(t *testing.T, args ...string) (string, error) {
	t.Helper()
	out, err := exec.Command("docker", args...).CombinedOutput() //nolint:gosec // fixed docker CLI, test only
	return strings.TrimSpace(string(out)), err
}

func toolImage(t *testing.T, proj string) string {
	t.Helper()
	img, err := docker(t, "inspect", "--format", "{{.Config.Image}}", proj+"-s3-init-1")
	if err != nil {
		t.Fatalf("tool image: %v: %s", err, img)
	}
	return img
}

// run starts a throwaway container as uid with the given extra args and entrypoint command.
func run(t *testing.T, proj, uid string, mounts []string, entry string, cmd ...string) (string, error) {
	t.Helper()
	args := []string{"run", "--rm", "--network", proj + "_runner", "--user", uid, "--entrypoint", entry}
	for _, m := range mounts {
		args = append(args, "-v", m)
	}
	return docker(t, append(append(args, toolImage(t, proj)), cmd...)...)
}

func tlsVolume(proj string) string { return proj + "_runner-tls-api:/tls:ro" }

func TestHealthOverMutualTLS(t *testing.T) {
	proj := project(t)
	out, err := run(t, proj, "65532", []string{tlsVolume(proj)}, "curl", "-sS", "--max-time", "10", "--tlsv1.3", "--cacert", "/tls/ca.pem",
		"--cert", "/tls/api.pem", "--key", "/tls/api-key.pem", "https://runner:8443/v1/health")
	if err != nil {
		t.Fatalf("health: %v: %s", err, out)
	}
	var got map[string]string
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("body %q: %v", out, err)
	}
	exp, err := time.Parse(time.RFC3339, got["cert_expires_at"])
	if err != nil || time.Until(exp) < 80*24*time.Hour {
		t.Fatalf("cert_expires_at = %q (%v), want about 90 days ahead", got["cert_expires_at"], err)
	}
	if got["backend"] != "container" || got["scope"] != proj {
		t.Fatalf("health = %v, want backend container and scope %s", got, proj)
	}
}

func TestClientWithoutAcceptedCertificateRefused(t *testing.T) {
	proj := project(t)
	rogue := t.TempDir()
	noChown := func(string, int, int) error { return nil }
	if _, err := Generate(CertOptions{APIDir: filepath.Join(rogue, "api"), RunnerDir: filepath.Join(rogue, "runner"), Chown: noChown}); err != nil {
		t.Fatal(err)
	}
	// Readable by any uid in the container, whoever owns the files on this host.
	err := filepath.WalkDir(rogue, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return os.Chmod(p, 0o755) //nolint:gosec // test fixture readable by the container
		}
		return os.Chmod(p, 0o644) //nolint:gosec // test fixture readable by the container
	})
	if err != nil {
		t.Fatal(err)
	}
	mounts := []string{tlsVolume(proj), rogue + ":/rogue:ro"}
	base := []string{"-sS", "--max-time", "10", "--tlsv1.3", "--cacert", "/tls/ca.pem"}
	tests := []struct {
		name string
		args []string
	}{
		{"no client certificate", nil},
		{"certificate from another CA", []string{"--cert", "/rogue/api/api.pem", "--key", "/rogue/api/api-key.pem"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			args := append(append(base, tt.args...), "https://runner:8443/v1/health")
			out, err := run(t, proj, "65532", mounts, "curl", args...)
			if err == nil || strings.Contains(out, "backend") {
				t.Fatalf("a client without an accepted certificate got through: err=%v out=%q", err, out)
			}
			var ee *exec.ExitError
			if !errors.As(err, &ee) {
				t.Fatalf("docker did not run: %v: %s", err, out)
			}
		})
	}
}

func TestKeyFilesReadableByTheirServiceOnly(t *testing.T) {
	proj := project(t)
	api, runner := proj+"_runner-tls-api:/v:ro", proj+"_runner-secrets:/v:ro"
	tests := []struct {
		name, volume, uid, file string
		want                    bool
	}{
		{"api key as the api", api, "65532", "api-key.pem", true},
		{"api certificate as the api", api, "65532", "api.pem", true},
		{"api CA as the api", api, "65532", "ca.pem", true},
		{"api key as another uid", api, "1000", "api-key.pem", false},
		{"api key as the runner's uid is root, which may read anything", api, "0", "api-key.pem", true},
		{"runner key as the runner", runner, "0", "runner-key.pem", true},
		{"control key as the runner", runner, "0", "control_ed25519", true},
		{"host seed as the runner", runner, "0", "host-seed", true},
		{"runner key as the api", runner, "65532", "runner-key.pem", false},
		{"control key as the api", runner, "65532", "control_ed25519", false},
		{"host seed as the api", runner, "65532", "host-seed", false},
		{"runner key as another uid", runner, "1000", "runner-key.pem", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := run(t, proj, tt.uid, []string{tt.volume}, "sh", "-c", "cat /v/"+tt.file+" >/dev/null")
			if (err == nil) != tt.want {
				t.Fatalf("read %s as uid %s: err=%v out=%q, want readable=%v", tt.file, tt.uid, err, out, tt.want)
			}
		})
	}
}

// runnerCall sends one request to the real runner over mTLS and returns the status and the body.
func runnerCall(t *testing.T, method, path, body string) (int, string) {
	t.Helper()
	proj := project(t)
	args := []string{"-sS", "--max-time", "30", "--tlsv1.3", "--cacert", "/tls/ca.pem", "--cert", "/tls/api.pem", "--key", "/tls/api-key.pem",
		"-X", method, "-w", "|%{http_code}", "https://runner:8443" + path}
	if body != "" {
		args = append(args, "-H", "Content-Type: application/json", "--data-binary", body)
	}
	out, err := run(t, proj, "65532", []string{tlsVolume(proj)}, "curl", args...)
	if err != nil {
		t.Fatalf("%s %s: %v: %s", method, path, err, out)
	}
	i := strings.LastIndex(out, "|")
	code, err := strconv.Atoi(out[i+1:])
	if err != nil {
		t.Fatalf("%s %s: no status in %q", method, path, out)
	}
	return code, out[:i]
}

func TestDiskRoutesOverMutualTLS(t *testing.T) {
	const req = `{"version":1,"checks":[{"id":"motd","item":"fixes","path":"/etc/motd","text":{"has_line":"hi"}}],"watch":[],"baseline":{}}`
	id := uuid.NewString()
	for _, tc := range []struct {
		name, method, path, body string
		code                     int
		want                     string
	}{
		{"list", "GET", "/v1/disks", "", 200, `"disks"`},
		{"delete of nothing is done", "DELETE", "/v1/disks/" + id, "", 204, ""},
		{"check of no disk", "POST", "/v1/disks/" + id + "/check", req, 404, `"not_found"`},
		{"check of an invalid request", "POST", "/v1/disks/" + id + "/check", `{"version":1}`, 400, `"bad_request"`},
		{"detach of no machine", "POST", "/v1/machines/" + id + "/detach", "", 404, `"not_found"`},
		{"a disk id that is not a uuid", "DELETE", "/v1/disks/not-a-uuid", "", 400, `"bad_request"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, body := runnerCall(t, tc.method, tc.path, tc.body)
			if code != tc.code || !strings.Contains(body, tc.want) {
				t.Fatalf("%s %s = %d %q, want %d containing %q", tc.method, tc.path, code, body, tc.code, tc.want)
			}
		})
	}
}
