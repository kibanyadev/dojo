//go:build integration

package server_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/kibanyadev/dojo/internal/runnerapi"
	"github.com/kibanyadev/dojo/internal/server"
	"github.com/kibanyadev/dojo/internal/server/repo"
)

// curlRunner is the API's runner client for a test on the host: the real runner has no published port, so each
// call comes from a throwaway container on the runner network, with the API's own certificates (the same way
// internal/runnerapi's stack tests reach it).
type curlRunner struct {
	server.Runner // the calls a test does not make
	t             *testing.T
}

func (c curlRunner) call(method, path, body string) (int, string) {
	c.t.Helper()
	proj := composeProject(c.t)
	img, err := exec.Command("docker", "inspect", "--format", "{{.Config.Image}}", proj+"-s3-init-1").Output()
	if err != nil {
		c.t.Fatalf("tool image: %v", err)
	}
	args := []string{"run", "--rm", "--network", proj + "_runner", "--user", "65532", "--entrypoint", "curl",
		"-v", proj + "_runner-tls-api:/tls:ro", strings.TrimSpace(string(img)),
		"-sS", "--max-time", "120", "--tlsv1.3", "--cacert", "/tls/ca.pem", "--cert", "/tls/api.pem", "--key", "/tls/api-key.pem",
		"-X", method, "-w", "\n%{http_code}", "https://runner:8443" + path}
	if body != "" {
		args = append(args, "-H", "Content-Type: application/json", "-d", body)
	}
	out, err := exec.Command("docker", args...).CombinedOutput()
	if err != nil {
		c.t.Fatalf("runner %s %s: %v %s", method, path, err, out)
	}
	text := strings.TrimSpace(string(out))
	i := strings.LastIndex(text, "\n")
	var code int
	_, _ = fmt.Sscanf(text[i+1:], "%d", &code)
	return code, strings.TrimSpace(text[:max(i, 0)])
}

func (c curlRunner) List(context.Context) ([]runnerapi.Machine, error) {
	code, body := c.call("GET", "/v1/machines", "")
	if code != 200 {
		return nil, fmt.Errorf("list: %d %s", code, body)
	}
	var out struct {
		Machines []runnerapi.Machine `json:"machines"`
	}
	return out.Machines, json.Unmarshal([]byte(body), &out)
}

func (c curlRunner) Create(_ context.Context, id, kind string) (runnerapi.Instance, error) {
	code, body := c.call("PUT", "/v1/machines/"+id, `{"kind":"`+kind+`"}`)
	var in runnerapi.Instance
	if code != 200 {
		return in, fmt.Errorf("create: %d %s", code, body)
	}
	return in, json.Unmarshal([]byte(body), &in)
}

func (c curlRunner) Destroy(_ context.Context, id string) error {
	if code, body := c.call("DELETE", "/v1/machines/"+id, ""); code != 204 {
		return fmt.Errorf("destroy: %d %s", code, body)
	}
	return nil
}

// DeleteDisk is DELETE /v1/disks/{id}: the runner removes a detached disk's volumes and its marker (R82).
func (c curlRunner) DeleteDisk(_ context.Context, id string) error {
	if code, body := c.call("DELETE", "/v1/disks/"+id, ""); code != 204 {
		return fmt.Errorf("delete disk: %d %s", code, body)
	}
	return nil
}

func (c curlRunner) listed(id string) bool {
	c.t.Helper()
	ms, err := c.List(context.Background())
	if err != nil {
		c.t.Fatal(err)
	}
	for _, m := range ms {
		if m.ID == id {
			return true
		}
	}
	return false
}

func reconcileFixture(t *testing.T) (*server.Reconciler, curlRunner, string) {
	t.Helper()
	l := machinesLearner(t)
	store, err := repo.Open(context.Background(), apiDBURL(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	rn := curlRunner{t: t}
	return &server.Reconciler{Store: store, Runner: rn}, rn, l
}

// A container the runner made for an id no row holds is destroyed; one a row owns is left alone (design 3.11).
func TestReconcilerDestroysAnOrphanOnTheRealRunner(t *testing.T) {
	r, rn, l := reconcileFixture(t)
	ctx := context.Background()
	orphan, owned := uuid.NewString(), uuid.NewString()
	for _, id := range []string{orphan, owned} {
		if _, err := rn.Create(ctx, id, runnerapi.KindLab); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { _ = rn.Destroy(ctx, orphan); _ = rn.Destroy(ctx, owned) })
	asOwner(t, machineSQL(l, "kind, item_id, state, step, runner_id, instance_id", "'lab', 'support-l1/c', 'ready', 'key', '"+owned+"', 'i-owned'"))
	// Untouched for 5 minutes: only its presence in the runner's list keeps the row from being lost.
	asOwner(t, "UPDATE machines SET updated_at = now() - interval '5 minutes' WHERE runner_id = '"+owned+"'")

	res, err := r.Reconcile(ctx)
	if err != nil || res.Skipped {
		t.Fatalf("pass: %+v %v", res, err)
	}
	if rn.listed(orphan) {
		t.Fatal("the orphan instance is still there")
	}
	if !rn.listed(owned) {
		t.Fatal("the instance a row owns was destroyed")
	}
	if got := strings.TrimSpace(asOwner(t, "SELECT state FROM machines WHERE runner_id = '"+owned+"'")); got != "ready" {
		t.Fatalf("a row whose instance is listed went %q", got)
	}
}

// A held row whose instance is gone fails (lost) with lab.failed, but only after 2 minutes and never under a
// live lease.
func TestReconcilerLosesARowWhoseInstanceVanished(t *testing.T) {
	r, rn, l := reconcileFixture(t)
	// A live instance a row owns keeps the list non-empty, as on a runner that still sees its machines.
	live := uuid.NewString()
	if _, err := rn.Create(context.Background(), live, runnerapi.KindLab); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rn.Destroy(context.Background(), live) })
	asOwner(t, "INSERT INTO machines (kind, state, runner_id, instance_id, expires_at) VALUES ('lab', 'warm', '"+live+"', 'i-live', now() + interval '1 hour')")
	ins := func(vals, age string) string {
		id := strings.Fields(asOwner(t, "INSERT INTO machines (kind, state, step, runner_id, instance_id, expires_at"+vals))[0]
		asOwner(t, "UPDATE machines SET updated_at = now() - interval '"+age+"' WHERE id = '"+id+"'")
		return id
	}
	pool := ") VALUES ('lab', 'warm', NULL, gen_random_uuid(), 'i-gone-' || substr(gen_random_uuid()::text, 1, 8), now() + interval '1 hour') RETURNING id"
	mine := strings.Fields(asOwner(t, machineSQL(l, "kind, item_id, state, step, runner_id, instance_id, expires_at",
		"'lab', 'support-l1/c', 'ready', 'key', gen_random_uuid(), 'i-gone-mine', now() + interval '1 hour'")+" RETURNING id"))[0]
	asOwner(t, "UPDATE machines SET updated_at = now() - interval '3 minutes' WHERE id = '"+mine+"'")
	young := ins(pool, "1 minute")
	leased := ins(pool, "3 minutes")
	asOwner(t, "UPDATE machines SET lease_until = now() + interval '1 minute', updated_at = now() - interval '3 minutes' WHERE id = '"+leased+"'")
	old := ins(pool, "3 minutes")

	res, err := r.Reconcile(context.Background())
	if err != nil || res.Lost != 2 {
		t.Fatalf("pass: %+v %v", res, err)
	}
	state := func(id string) string {
		return strings.TrimSpace(asOwner(t, "SELECT state || '/' || coalesce(end_reason, '') || '/' || coalesce(runner_id::text, '') || coalesce(instance_id, '') FROM machines WHERE id = '"+id+"'"))
	}
	for _, id := range []string{mine, old} {
		if got := state(id); got != "failed/lost/" {
			t.Fatalf("%s: %s", id, got)
		}
	}
	for _, id := range []string{young, leased} {
		if got := state(id); !strings.HasPrefix(got, "warm//") || !strings.Contains(got, "i-gone-") {
			t.Fatalf("%s must be untouched: %s", id, got)
		}
	}
	if n := strings.TrimSpace(asOwner(t, "SELECT count(*) FROM events WHERE learner_id = '"+l+"' AND type = 'lab.failed' AND payload->>'reason' = 'vm' AND payload->>'item_id' = 'support-l1/c'")); n != "1" {
		t.Fatalf("lab.failed events: %s", n)
	}
	// A second pass finds nothing more to do.
	if res, err := r.Reconcile(context.Background()); err != nil || res.Lost != 0 {
		t.Fatalf("second pass: %+v %v", res, err)
	}
}

// A container removed behind the API's back leaves its network and volume; the pass that marks the row lost
// frees them first, so no scope object remains for that runner id (#312).
func TestReconcilerLostFreesTheMachinesNetworkAndVolume(t *testing.T) {
	r, rn, _ := reconcileFixture(t)
	ctx := context.Background()
	live, gone := uuid.NewString(), uuid.NewString()
	for _, id := range []string{live, gone} {
		if _, err := rn.Create(ctx, id, runnerapi.KindLab); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { _ = rn.Destroy(ctx, live); _ = rn.Destroy(ctx, gone) })
	asOwner(t, "INSERT INTO machines (kind, state, runner_id, instance_id, expires_at) VALUES ('lab', 'warm', '"+live+"', 'i-live', now() + interval '1 hour')")
	goneRow := strings.Fields(asOwner(t, "INSERT INTO machines (kind, state, runner_id, instance_id, expires_at) VALUES ('lab', 'warm', '"+gone+"', 'i-gone', now() + interval '1 hour') RETURNING id"))[0]
	asOwner(t, "UPDATE machines SET updated_at = now() - interval '5 minutes' WHERE runner_id IN ('"+live+"', '"+gone+"')")

	name := "dojo-m-" + gone
	if out, err := exec.Command("docker", "rm", "-f", name).CombinedOutput(); err != nil {
		t.Fatalf("docker rm %s: %v %s", name, err, out)
	}
	holds := func(kind string) bool {
		for _, o := range scopeObjects(t, kind) {
			if strings.HasPrefix(o, name) {
				return true
			}
		}
		return false
	}
	for _, kind := range []string{"network", "volume"} {
		if !holds(kind) {
			t.Fatalf("setup: expected the %s of a machine whose container was removed", kind)
		}
	}

	res, err := r.Reconcile(ctx)
	if err != nil || res.Lost != 1 || res.Blocked {
		t.Fatalf("pass: %+v %v", res, err)
	}
	if got := strings.TrimSpace(asOwner(t, "SELECT state || '/' || end_reason || '/' || coalesce(runner_id::text, '') FROM machines WHERE id = '"+goneRow+"'")); got != "failed/lost/" {
		t.Fatalf("lost row: %s", got)
	}
	for _, kind := range []string{"network", "volume"} {
		if holds(kind) {
			t.Fatalf("the lost machine's %s is still there: %v", kind, scopeObjects(t, kind))
		}
	}
	if !rn.listed(live) {
		t.Fatal("the live machine was destroyed")
	}
}
