//go:build integration

package docker

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

const testScope = "dojo-pr2-test"

// DOJO_DOCKER_SOCKET is test-only here; the runner binary has its own config (PR 5/7).
func socketPath() string {
	if p := os.Getenv("DOJO_DOCKER_SOCKET"); p != "" {
		return p
	}
	if h, ok := strings.CutPrefix(os.Getenv("DOCKER_HOST"), "unix://"); ok {
		return h
	}
	return "/var/run/docker.sock"
}

// TestRealDaemon drives every call against the local daemon; all objects carry dojo.scope=dojo-pr2-test.
func TestRealDaemon(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	c := New(socketPath())
	labels := map[string]string{"dojo.scope": testScope, "dojo.machine": "pr2", "dojo.kind": "lab"}
	const name, nname, vname, subnet = "dojo-m-pr2-ctr", "dojo-m-pr2-net", "dojo-m-pr2-vol", "10.213.255.0/29"
	clean := func() {
		bg := context.Background()
		_ = c.ContainerRemove(bg, name)
		_ = c.NetworkRemove(bg, nname)
		_ = c.VolumeRemove(bg, vname)
		_ = c.NetworkRemove(bg, nname+"-b")
	}
	clean()
	t.Cleanup(clean)

	if _, err := c.ImageInspect(ctx, "alpine:3.24"); err != nil {
		t.Fatalf("image alpine:3.24 must be present locally: %v", err)
	}
	if _, err := c.ImageInspect(ctx, "dojo-pr2-missing:none"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing image = %v, want ErrNotFound", err)
	}
	if _, err := c.NetworkCreate(ctx, NetworkSpec{Name: nname, Subnet: subnet, Labels: labels}); err != nil {
		t.Fatal(err)
	}
	_, err := c.NetworkCreate(ctx, NetworkSpec{Name: nname + "-b", Subnet: subnet, Labels: labels})
	t.Logf("overlapping subnet: %v (IsPoolOverlap=%v, conflict=%v)", err, IsPoolOverlap(err), errors.Is(err, ErrConflict))
	if err == nil || !IsPoolOverlap(err) {
		t.Fatalf("overlap not detected: %v", err)
	}
	n, err := c.NetworkInspect(ctx, nname)
	if err != nil || !n.Internal || len(n.IPAM.Config) != 1 || n.IPAM.Config[0].Subnet != subnet {
		t.Fatalf("inspect = %+v, %v", n, err)
	}
	all, err := c.NetworkList(ctx)
	found := false
	for _, x := range all {
		found = found || x.Name == nname
	}
	if err != nil || !found {
		t.Fatalf("list: found=%v err=%v", found, err)
	}
	if err := c.VolumeCreate(ctx, vname, labels); err != nil {
		t.Fatal(err)
	}

	vols, err := c.VolumeList(ctx, "dojo.scope="+testScope)
	if err != nil || len(vols) != 1 || vols[0].Name != vname {
		t.Fatalf("volume list = %+v, %v", vols, err)
	}

	spec := MachineSpec{Name: name, Image: "alpine:3.24", Cmd: []string{"sleep", "300"}, Network: nname, Volumes: []VolumeMount{{vname, "/etc"}},
		Memory: 64 << 20, PidsLimit: 128, NanoCPUs: 5e8, Labels: labels}
	id, err := c.ContainerCreate(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.ContainerCreate(ctx, spec); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate name = %v, want ErrConflict", err)
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	tw.WriteHeader(&tar.Header{Name: "hello", Mode: 0o600, Size: 2})
	tw.Write([]byte("hi"))
	tw.Close()
	if err := c.ContainerArchive(ctx, id, "/tmp", &buf); err != nil {
		t.Fatal(err)
	}
	if err := c.ContainerStart(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := c.ContainerUpdate(ctx, id, Update{Memory: 96 << 20}); err != nil {
		t.Fatal(err)
	}
	ci, err := c.ContainerInspect(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	if ci.ID != id || ci.Config.Labels["dojo.scope"] != testScope || ci.HostConfig.Memory != 96<<20 ||
		ci.HostConfig.PidsLimit != 128 || ci.NetworkSettings.Networks[nname].IPAddress == "" {
		t.Fatalf("inspect = %+v", ci)
	}
	list, err := c.ContainerList(ctx, "dojo.scope="+testScope)
	if err != nil || len(list) != 1 || list[0].ID != id {
		t.Fatalf("list = %+v, %v", list, err)
	}
	// self-inspect shape: the id is also accepted in short form
	if _, err := c.ContainerInspect(ctx, id[:12]); err != nil {
		t.Fatal(err)
	}

	if err := c.ContainerRemove(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := c.ContainerRemove(ctx, id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second remove = %v, want ErrNotFound", err)
	}
	if err := c.NetworkRemove(ctx, nname); err != nil {
		t.Fatal(err)
	}
	if err := c.VolumeRemove(ctx, vname); err != nil {
		t.Fatal(err)
	}
	if err := c.NetworkRemove(ctx, nname); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second network remove = %v, want ErrNotFound", err)
	}
	if err := c.VolumeRemove(ctx, vname); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second volume remove = %v, want ErrNotFound", err)
	}
}
