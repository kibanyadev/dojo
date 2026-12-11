package docker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

type seen struct{ method, uri, ctype, body string }

// fake serves h on a unix socket and returns a client for it plus the requests it saw.
func fake(t *testing.T, status int, reply string) (*Client, *[]seen) {
	t.Helper()
	var got []seen
	dir, err := os.MkdirTemp(sockDir(), "dk")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	l, err := net.Listen("unix", filepath.Join(dir, "d.sock"))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = append(got, seen{r.Method, r.URL.RequestURI(), r.Header.Get("Content-Type"), string(b)})
		w.WriteHeader(status)
		io.WriteString(w, reply)
	}))
	srv.Listener = l
	srv.Start()
	t.Cleanup(srv.Close)
	return New(l.Addr().String()), &got
}

func sevenVolumes(name string) []VolumeMount {
	var v []VolumeMount
	for _, p := range StatePaths {
		v = append(v, VolumeMount{name + "-" + strings.ReplaceAll(p[1:], "/", "-"), p})
	}
	return v
}

var scoped = map[string]string{"dojo.scope": "s"}

func goodSpec() MachineSpec {
	return MachineSpec{Name: "dojo-m-1", Image: "lab:1", Network: "dojo-m-1", Volumes: sevenVolumes("dojo-m-1"),
		Memory: 1 << 30, PidsLimit: 512, NanoCPUs: 1e9, Labels: map[string]string{"dojo.scope": "s"}}
}

// goldenBody is 3.11's container: cap-drop ALL plus the twelve capabilities, writable-cgroups only,
// private cgroup namespace, tmpfs on /run, /run/lock and /tmp, seven state volumes (R70), 1 GiB with equal
// swap, 512 pids, 1 CPU, container=docker, StopSignal SIGRTMIN+3. Nothing else.
const goldenBody = `{"Image":"lab:1","Env":["container=docker"],"Labels":{"dojo.scope":"s"},"StopSignal":"SIGRTMIN+3",
"HostConfig":{"NetworkMode":"dojo-m-1","CapDrop":["ALL"],
"CapAdd":["CHOWN","DAC_OVERRIDE","FOWNER","FSETID","KILL","SETGID","SETUID","SETPCAP","NET_BIND_SERVICE","SYS_CHROOT","AUDIT_WRITE","SETFCAP"],
"CgroupnsMode":"private","SecurityOpt":["writable-cgroups=true"],"Tmpfs":{"/run":"rw,nosuid,nodev,noexec","/run/lock":"rw,nosuid,nodev,noexec","/tmp":"rw,nosuid,nodev"},
"Mounts":[{"Type":"volume","Source":"dojo-m-1-etc","Target":"/etc"},{"Type":"volume","Source":"dojo-m-1-var","Target":"/var"},
{"Type":"volume","Source":"dojo-m-1-srv","Target":"/srv"},{"Type":"volume","Source":"dojo-m-1-home","Target":"/home"},{"Type":"volume","Source":"dojo-m-1-root","Target":"/root"},
{"Type":"volume","Source":"dojo-m-1-opt","Target":"/opt"},{"Type":"volume","Source":"dojo-m-1-usr-local","Target":"/usr/local"}],
"PidsLimit":512,"Memory":1073741824,"MemorySwap":1073741824,"NanoCpus":1000000000}}`

func TestRequestShapes(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name, method, uri, body, reply string
		call                           func(c *Client) error
	}{
		{"image inspect", "GET", "/v1.44/images/ghcr.io/x/lab:1/json", "", `{"Id":"sha256:a"}`,
			func(c *Client) error { _, err := c.ImageInspect(ctx, "ghcr.io/x/lab:1"); return err }},
		{"network create", "POST", "/v1.44/networks/create",
			`{"Name":"dojo-m-1","Driver":"bridge","Internal":true,"IPAM":{"Config":[{"Subnet":"10.213.0.0/29"}]},"Labels":{"dojo.scope":"s"}}`, `{"Id":"n1"}`,
			func(c *Client) error {
				id, err := c.NetworkCreate(ctx, NetworkSpec{Name: "dojo-m-1", Subnet: "10.213.0.0/29", Labels: map[string]string{"dojo.scope": "s"}})
				if err == nil && id != "n1" {
					t.Errorf("id = %q", id)
				}
				return err
			}},
		{"network list", "GET", "/v1.44/networks", "", `[{"Id":"n1","Name":"x","IPAM":{"Config":[{"Subnet":"10.213.0.0/29"}]}}]`,
			func(c *Client) error {
				n, err := c.NetworkList(ctx)
				if err == nil && (len(n) != 1 || n[0].IPAM.Config[0].Subnet != "10.213.0.0/29") {
					t.Errorf("networks = %+v", n)
				}
				return err
			}},
		{"network inspect", "GET", "/v1.44/networks/dojo-m-1", "", `{"Id":"n1"}`,
			func(c *Client) error { _, err := c.NetworkInspect(ctx, "dojo-m-1"); return err }},
		{"network connect", "POST", "/v1.44/networks/dojo-m-1/connect", `{"Container":"runner"}`, ``,
			func(c *Client) error { return c.NetworkConnect(ctx, "dojo-m-1", "runner") }},
		{"network disconnect", "POST", "/v1.44/networks/dojo-m-1/disconnect", `{"Container":"runner","Force":true}`, ``,
			func(c *Client) error { return c.NetworkDisconnect(ctx, "dojo-m-1", "runner") }},
		{"network remove", "DELETE", "/v1.44/networks/dojo-m-1", "", ``,
			func(c *Client) error { return c.NetworkRemove(ctx, "dojo-m-1") }},
		{"volume create", "POST", "/v1.44/volumes/create", `{"Name":"dojo-m-v","Labels":{"dojo.scope":"s"}}`, `{"Name":"v"}`,
			func(c *Client) error { return c.VolumeCreate(ctx, "dojo-m-v", map[string]string{"dojo.scope": "s"}) }},
		{"volume remove", "DELETE", "/v1.44/volumes/dojo-m-v", "", ``,
			func(c *Client) error { return c.VolumeRemove(ctx, "dojo-m-v") }},
		{"container create", "POST", "/v1.44/containers/create?name=dojo-m-1", goldenBody, `{"Id":"c1"}`,
			func(c *Client) error {
				id, err := c.ContainerCreate(ctx, goodSpec())
				if err == nil && id != "c1" {
					t.Errorf("id = %q", id)
				}
				return err
			}},
		{"volume list", "GET", "/v1.44/volumes?filters=%7B%22label%22%3A%5B%22dojo.scope%3Ds%22%5D%7D", "", `{"Volumes":[{"Name":"dojo-m-v","Labels":{"dojo.scope":"s"}}],"Warnings":null}`,
			func(c *Client) error {
				v, err := c.VolumeList(ctx, "dojo.scope=s")
				if err == nil && (len(v) != 1 || v[0].Name != "dojo-m-v") {
					t.Errorf("volumes = %+v", v)
				}
				return err
			}},
		{"volume inspect", "GET", "/v1.44/volumes/dojo-m-v", "", `{"Name":"dojo-m-v","CreatedAt":"2026-12-11T09:00:00Z"}`,
			func(c *Client) error {
				v, err := c.VolumeInspect(ctx, "dojo-m-v")
				if err == nil && v.CreatedAt != "2026-12-11T09:00:00Z" {
					t.Errorf("volume = %+v", v)
				}
				return err
			}},
		{"container stop", "POST", "/v1.44/containers/c1/stop?t=30", "", ``,
			func(c *Client) error { return c.ContainerStop(ctx, "c1") }},
		{"container start", "POST", "/v1.44/containers/c1/start", "", ``,
			func(c *Client) error { return c.ContainerStart(ctx, "c1") }},
		{"container inspect", "GET", "/v1.44/containers/c1/json", "", `{"Id":"c1","State":{"Running":true},"NetworkSettings":{"Networks":{"n":{"IPAddress":"10.213.0.3"}}}}`,
			func(c *Client) error {
				ci, err := c.ContainerInspect(ctx, "c1")
				if err == nil && (!ci.State.Running || ci.NetworkSettings.Networks["n"].IPAddress != "10.213.0.3") {
					t.Errorf("inspect = %+v", ci)
				}
				return err
			}},
		{"container update", "POST", "/v1.44/containers/c1/update", `{"Memory":1073741824,"MemorySwap":1073741824,"PidsLimit":512,"NanoCpus":1000000000}`, `{}`,
			func(c *Client) error {
				return c.ContainerUpdate(ctx, "c1", Update{Memory: 1 << 30, PidsLimit: 512, NanoCPUs: 1e9})
			}},
		{"container archive", "PUT", "/v1.44/containers/c1/archive?path=%2Fusr%2Flocal%2Flib%2Fdojo", "TARBYTES", ``,
			func(c *Client) error {
				return c.ContainerArchive(ctx, "c1", "/usr/local/lib/dojo", strings.NewReader("TARBYTES"))
			}},
		{"container remove", "DELETE", "/v1.44/containers/c1?force=true", "", ``,
			func(c *Client) error { return c.ContainerRemove(ctx, "c1") }},
		{"container list", "GET", "/v1.44/containers/json?all=1&filters=%7B%22label%22%3A%5B%22dojo.scope%3Ds%22%5D%7D", "", `[{"Id":"c1","Names":["/n"],"Labels":{"dojo.scope":"s"}}]`,
			func(c *Client) error {
				l, err := c.ContainerList(ctx, "dojo.scope=s")
				if err == nil && (len(l) != 1 || l[0].Labels["dojo.scope"] != "s") {
					t.Errorf("list = %+v", l)
				}
				return err
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, got := fake(t, 200, tt.reply)
			if err := tt.call(c); err != nil {
				t.Fatal(err)
			}
			if len(*got) != 1 {
				t.Fatalf("requests = %d", len(*got))
			}
			g := (*got)[0]
			if g.method != tt.method || g.uri != tt.uri {
				t.Errorf("request = %s %s, want %s %s", g.method, g.uri, tt.method, tt.uri)
			}
			if tt.body != "" && strings.HasPrefix(tt.body, "{") {
				var a, b any
				json.Unmarshal([]byte(g.body), &a)
				json.Unmarshal([]byte(tt.body), &b)
				aj, _ := json.Marshal(a)
				bj, _ := json.Marshal(b)
				if string(aj) != string(bj) {
					t.Errorf("body = %s\nwant   %s", g.body, tt.body)
				}
			} else if g.body != tt.body {
				t.Errorf("body = %q, want %q", g.body, tt.body)
			}
		})
	}
}

func TestRefusesBadNamesAndUnlistedCalls(t *testing.T) {
	ctx := context.Background()
	c, got := fake(t, 200, `{}`)
	for _, id := range []string{"", "../etc", "a/b", "a?x=1", "a b", "-x", "a%2f", "c1/json?x"} {
		if _, err := c.ContainerInspect(ctx, id); !errors.Is(err, ErrInvalid) {
			t.Errorf("ContainerInspect(%q) = %v, want ErrInvalid", id, err)
		}
	}
	for _, img := range []string{"a/../b", "a/./b", "a//b", "a./b", "a/b.", "/a", "a/", "", "-a"} {
		if _, err := c.ImageInspect(ctx, img); !errors.Is(err, ErrInvalid) {
			t.Errorf("ImageInspect(%q) = %v", img, err)
		}
	}
	bad := map[string]func(*MachineSpec){
		"name host":      func(m *MachineSpec) { m.Name = "host" },
		"name slash":     func(m *MachineSpec) { m.Name = "dojo-a/b" },
		"image bad":      func(m *MachineSpec) { m.Image = "a/./b" },
		"image empty":    func(m *MachineSpec) { m.Image = "" },
		"net host":       func(m *MachineSpec) { m.Network = "host" },
		"net bridge":     func(m *MachineSpec) { m.Network = "bridge" },
		"net none":       func(m *MachineSpec) { m.Network = "none" },
		"net container":  func(m *MachineSpec) { m.Network = "container:x" },
		"net compose":    func(m *MachineSpec) { m.Network = "dojo-it-api" },
		"volume compose": func(m *MachineSpec) { m.Volumes[0].Name = "dojo-it-db-data" },
		"volume bind":    func(m *MachineSpec) { m.Volumes[0].Name = "/etc" },
		"volume plain":   func(m *MachineSpec) { m.Volumes[0].Name = "data" },
		"path outside":   func(m *MachineSpec) { m.Volumes[0].Path = "/proc" },
		"path hosts":     func(m *MachineSpec) { m.Volumes[0].Path = "/etc/hosts" },
		"path twice":     func(m *MachineSpec) { m.Volumes[1].Path = "/etc" },
		"no scope":       func(m *MachineSpec) { delete(m.Labels, "dojo.scope") },
		"memory zero":    func(m *MachineSpec) { m.Memory = 0 },
		"memory huge":    func(m *MachineSpec) { m.Memory = maxMemory + 1 },
		"pids unlimited": func(m *MachineSpec) { m.PidsLimit = -1 },
		"pids huge":      func(m *MachineSpec) { m.PidsLimit = maxPids + 1 },
		"cpu huge":       func(m *MachineSpec) { m.NanoCPUs = maxNanoCPUs + 1 },
	}
	for name, mut := range bad {
		m := goodSpec()
		mut(&m)
		if _, err := c.ContainerCreate(ctx, m); !errors.Is(err, ErrInvalid) {
			t.Errorf("ContainerCreate(%s) = %v", name, err)
		}
	}
	for name, u := range map[string]Update{"mem": {Memory: maxMemory + 1}, "neg": {Memory: -1}, "pids": {PidsLimit: maxPids + 1}, "cpu": {NanoCPUs: maxNanoCPUs + 1}} {
		if err := c.ContainerUpdate(ctx, "c1", u); !errors.Is(err, ErrInvalid) {
			t.Errorf("ContainerUpdate(%s) = %v", name, err)
		}
	}
	for _, n := range []NetworkSpec{
		{"host", "10.213.0.0/29", scoped}, {"dojo-m-n", "10.213.0.0/24", scoped}, {"dojo-m-n", "192.168.0.0/29", scoped},
		{"dojo-m-n", "10.213.0.1/29", scoped}, {"dojo-m-n", "bogus", scoped}, {"dojo-m-n", "10.213.0.0/29", nil}} {
		if _, err := c.NetworkCreate(ctx, n); !errors.Is(err, ErrInvalid) {
			t.Errorf("NetworkCreate(%+v) = %v", n, err)
		}
	}
	if err := c.NetworkDisconnect(ctx, "dojo-m-n", "a/b"); !errors.Is(err, ErrInvalid) {
		t.Errorf("disconnect bad container = %v", err)
	}
	for _, n := range []string{"host", "bridge", "x", "dojo-it-api"} {
		if err := c.NetworkRemove(ctx, n); !errors.Is(err, ErrInvalid) {
			t.Errorf("NetworkRemove(%q) = %v", n, err)
		}
	}
	if err := c.VolumeCreate(ctx, "dojo-m-v", map[string]string{"a": "b"}); !errors.Is(err, ErrInvalid) {
		t.Errorf("unscoped volume = %v", err)
	}
	if err := c.NetworkConnect(ctx, "dojo-m-n", "a/b"); !errors.Is(err, ErrInvalid) {
		t.Errorf("connect bad container = %v", err)
	}
	if err := c.ContainerArchive(ctx, "c1", "relative", strings.NewReader("")); !errors.Is(err, ErrInvalid) {
		t.Errorf("relative archive path = %v", err)
	}
	if _, err := c.VolumeList(ctx); !errors.Is(err, ErrInvalid) {
		t.Errorf("unscoped volume list = %v", err)
	}
	if _, err := c.ContainerList(ctx); !errors.Is(err, ErrInvalid) {
		t.Errorf("unscoped list = %v", err)
	}
	if err := c.do(ctx, call{"GET", "/info", nil, 0}, "", nil, nil, nil); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("unlisted call = %v", err)
	}
	if len(*got) != 0 {
		t.Errorf("%d requests reached the daemon", len(*got))
	}
}

func TestContainerStopTreatsNotModifiedAsDone(t *testing.T) {
	c, _ := fake(t, http.StatusNotModified, ``)
	if err := c.ContainerStop(context.Background(), "c1"); err != nil {
		t.Fatalf("stop of a stopped container = %v", err)
	}
	c, _ = fake(t, http.StatusNotFound, `{"message":"no such container"}`)
	if err := c.ContainerStop(context.Background(), "c1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("stop of a missing container = %v", err)
	}
}

func TestErrorMapping(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		status int
		want   error
	}{{404, ErrNotFound}, {409, ErrConflict}, {500, nil}, {403, nil}}
	for _, tt := range tests {
		c, _ := fake(t, tt.status, `{"message":"boom"}`)
		err := c.ContainerStart(ctx, "c1")
		var ae *APIError
		if !errors.As(err, &ae) || ae.Status != tt.status || ae.Message != "boom" {
			t.Fatalf("%d: err = %v", tt.status, err)
		}
		if tt.want != nil && !errors.Is(err, tt.want) {
			t.Errorf("%d: not %v", tt.status, tt.want)
		}
		if tt.want == nil && (errors.Is(err, ErrNotFound) || errors.Is(err, ErrConflict)) {
			t.Errorf("%d mapped wrongly", tt.status)
		}
	}
	for _, o := range []struct {
		status int
		msg    string
		want   bool
	}{{403, "invalid pool request: Pool overlaps with other one on this address space", true},
		{409, "Pool overlaps with other one", false}, {403, "forbidden", false}, {500, "Pool overlaps", false}} {
		c, _ := fake(t, o.status, `{"message":"`+o.msg+`"}`)
		if got := IsPoolOverlap(c.NetworkRemove(ctx, "dojo-m-n")); got != o.want {
			t.Errorf("IsPoolOverlap(%d %q) = %v", o.status, o.msg, got)
		}
	}
	if IsPoolOverlap(errors.New("Pool overlaps")) {
		t.Error("non-API error matched")
	}
}

func TestBoundedBodyAndTimeout(t *testing.T) {
	ctx := context.Background()
	c, _ := fake(t, 200, strings.Repeat("a", maxBody+1))
	if _, err := c.ImageInspect(ctx, "x"); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Errorf("oversized body = %v", err)
	}
	c, _ = fake(t, 500, strings.Repeat("a", maxBody+1))
	if err := c.ContainerStart(ctx, "c1"); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Errorf("oversized error body = %v", err)
	}

	dir, _ := os.MkdirTemp(sockDir(), "dk")
	defer os.RemoveAll(dir)
	l, _ := net.Listen("unix", filepath.Join(dir, "d.sock"))
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	srv.Listener = l
	srv.Start()
	defer srv.Close()
	c = New(l.Addr().String())
	c.Timeout = 100 * time.Millisecond
	start := time.Now()
	if err := c.ContainerStart(ctx, "c1"); err == nil || time.Since(start) > 2*time.Second {
		t.Errorf("timeout err = %v after %v", err, time.Since(start))
	}
}

func TestRedirectsAreNotFollowed(t *testing.T) {
	var hits int
	dir, _ := os.MkdirTemp(sockDir(), "dk")
	defer os.RemoveAll(dir)
	l, _ := net.Listen("unix", filepath.Join(dir, "d.sock"))
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		http.Redirect(w, r, "/v1.44/info", http.StatusTemporaryRedirect)
	}))
	srv.Listener = l
	srv.Start()
	defer srv.Close()
	err := New(l.Addr().String()).ContainerStart(context.Background(), "c1")
	var ae *APIError
	if !errors.As(err, &ae) || ae.Status != 307 || hits != 1 {
		t.Errorf("err = %v, hits = %d", err, hits)
	}
}

// sockDir keeps unix socket paths short (macOS caps them near 104 bytes); Windows has no /tmp.
func sockDir() string {
	if runtime.GOOS == "windows" {
		return os.TempDir()
	}
	return "/tmp"
}
