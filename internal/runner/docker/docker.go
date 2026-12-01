// Package docker is the runner's own Docker Engine API client (technical design 3.11, R13). It speaks
// HTTP over the Unix socket and offers exactly the calls the container backend needs, each with typed
// request and answer structs. There is no generic call: the allowlist is the set of call values below.
package docker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const (
	apiVersion = "v1.44" // Docker 25 or later
	maxBody    = 8 << 20 // longest answer read, success or error
)

var (
	ErrNotFound   = errors.New("docker: not found") // HTTP 404
	ErrConflict   = errors.New("docker: conflict")  // HTTP 409
	ErrInvalid    = errors.New("docker: invalid argument")
	ErrNotAllowed = errors.New("docker: call not allowed")
)

// APIError is an error answer of the daemon.
type APIError struct {
	Status  int
	Message string
}

func (e *APIError) Error() string { return fmt.Sprintf("docker: %d %s", e.Status, e.Message) }

// Is maps 404 and 409 to the sentinels.
func (e *APIError) Is(t error) bool {
	return t == ErrNotFound && e.Status == http.StatusNotFound || t == ErrConflict && e.Status == http.StatusConflict
}

// IsPoolOverlap reports a network create refused because its subnet overlaps another network: the
// daemon answers 403 "Pool overlaps", not 409.
func IsPoolOverlap(err error) bool {
	var e *APIError
	return errors.As(err, &e) && e.Status == http.StatusForbidden && strings.Contains(e.Message, "Pool overlaps")
}

var (
	nameRE  = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)
	imageRE = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.:/@-]*$`)
	// machineRE names machine objects only (dojo-m-*), never compose-project ones; it excludes host, bridge, none and container:*.
	machineRE = regexp.MustCompile(`^dojo-m-[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)
)

// Fixed maxima for a machine's limits (3.11 uses 1 GiB, 512 pids, 1 CPU).
const (
	maxMemory   = 4 << 30
	maxPids     = 4096
	maxNanoCPUs = 4_000_000_000
	scopeLabel  = "dojo.scope"
	machineNet  = "10.213.0.0/16"
)

func validImage(ref string) error {
	ok := imageRE.MatchString(ref) && !strings.Contains(ref, "..")
	for _, seg := range strings.Split(ref, "/") {
		ok = ok && seg != "" && seg != "." && !strings.HasSuffix(seg, ".")
	}
	if !ok {
		return fmt.Errorf("%w: image %q", ErrInvalid, ref)
	}
	return nil
}

func validName(re *regexp.Regexp, what, v string) error {
	if !re.MatchString(v) || strings.Contains(v, "..") {
		return fmt.Errorf("%w: %s %q", ErrInvalid, what, v)
	}
	return nil
}

func needScope(labels map[string]string) error {
	if labels[scopeLabel] == "" {
		return fmt.Errorf("%w: label %s is required", ErrInvalid, scopeLabel)
	}
	return nil
}

func within(v, max int64) bool { return v > 0 && v <= max }

// call is one allowlisted endpoint: the path takes at most one validated %s.
type call struct {
	method, path string
	re           *regexp.Regexp
}

var (
	imageInspect  = call{"GET", "/images/%s/json", imageRE}
	netCreate     = call{"POST", "/networks/create", nil}
	netList       = call{"GET", "/networks", nil}
	netInspect    = call{"GET", "/networks/%s", machineRE}
	netConnect    = call{"POST", "/networks/%s/connect", machineRE}
	netDisconnect = call{"POST", "/networks/%s/disconnect", machineRE}
	netRemove     = call{"DELETE", "/networks/%s", machineRE}
	volCreate     = call{"POST", "/volumes/create", nil}
	volRemove     = call{"DELETE", "/volumes/%s", machineRE}
	volList       = call{"GET", "/volumes", nil}
	ctrCreate     = call{"POST", "/containers/create", nil}
	ctrStart      = call{"POST", "/containers/%s/start", nameRE}
	ctrInspect    = call{"GET", "/containers/%s/json", nameRE}
	ctrUpdate     = call{"POST", "/containers/%s/update", nameRE}
	ctrArchive    = call{"PUT", "/containers/%s/archive", nameRE}
	ctrRemove     = call{"DELETE", "/containers/%s", nameRE}
	ctrList       = call{"GET", "/containers/json", nil}
	allowed       = []call{imageInspect, netCreate, netList, netInspect, netConnect, netDisconnect, netRemove,
		volCreate, volRemove, volList, ctrCreate, ctrStart, ctrInspect, ctrUpdate, ctrArchive, ctrRemove, ctrList}
)

// Client talks to one daemon socket.
type Client struct {
	hc *http.Client
	// Timeout bounds each call (default 30 s).
	Timeout time.Duration
}

// New returns a client for the daemon on the Unix socket at path.
func New(socket string) *Client {
	d := &net.Dialer{Timeout: 5 * time.Second}
	return &Client{Timeout: 30 * time.Second, hc: &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return d.DialContext(ctx, "unix", socket) },
		}}}
}

// do runs one allowlisted call. id fills the path's %s after validation; body is sent as-is.
func (c *Client) do(ctx context.Context, k call, id string, q url.Values, body io.Reader, out any) error {
	ok := false
	for _, a := range allowed {
		ok = ok || a == k
	}
	if !ok {
		return fmt.Errorf("%w: %s %s", ErrNotAllowed, k.method, k.path)
	}
	path := k.path
	if k.re != nil {
		if !k.re.MatchString(id) || strings.Contains(id, "..") {
			return fmt.Errorf("%w: %q", ErrInvalid, id)
		}
		path = fmt.Sprintf(k.path, id)
	}
	ctx, cancel := context.WithTimeout(ctx, c.Timeout)
	defer cancel()
	u := "http://docker/" + apiVersion + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, k.method, u, body)
	if err != nil {
		return err
	}
	if k.method == "PUT" {
		req.Header.Set("Content-Type", "application/x-tar")
	} else if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return err
	}
	if len(b) > maxBody {
		return fmt.Errorf("docker: response too large (%s %s)", k.method, path)
	}
	if resp.StatusCode/100 != 2 {
		e := &APIError{Status: resp.StatusCode, Message: strings.TrimSpace(string(b))}
		var m struct{ Message string }
		if json.Unmarshal(b, &m) == nil && m.Message != "" {
			e.Message = m.Message
		}
		return e
	}
	if out != nil && len(b) > 0 {
		return json.Unmarshal(b, out)
	}
	return nil
}

func js(v any) io.Reader { b, _ := json.Marshal(v); return bytes.NewReader(b) }

// Image is the part of an image inspect the backend reads.
type Image struct{ ID string }

// ImageInspect checks that an image exists locally.
func (c *Client) ImageInspect(ctx context.Context, ref string) (Image, error) {
	if err := validImage(ref); err != nil {
		return Image{}, err
	}
	var r struct{ Id string }
	err := c.do(ctx, imageInspect, ref, nil, nil, &r)
	return Image{r.Id}, err
}

// NetworkSpec asks for an internal bridge network on an explicit subnet.
type NetworkSpec struct {
	Name, Subnet string
	Labels       map[string]string
}

// Network is a network as inspect and list return it.
type Network struct {
	ID       string `json:"Id"`
	Name     string
	Internal bool
	Labels   map[string]string
	IPAM     struct {
		Config []struct{ Subnet, Gateway string }
	}
}

// NetworkCreate makes an internal bridge network and returns its id.
func (c *Client) NetworkCreate(ctx context.Context, s NetworkSpec) (string, error) {
	p, err := netip.ParsePrefix(s.Subnet)
	if e := validName(machineRE, "network", s.Name); e != nil {
		return "", e
	}
	if err != nil || p.Bits() != 29 || !netip.MustParsePrefix(machineNet).Contains(p.Addr()) || p.Masked() != p {
		return "", fmt.Errorf("%w: subnet %q must be a /29 inside %s", ErrInvalid, s.Subnet, machineNet)
	}
	if err := needScope(s.Labels); err != nil {
		return "", err
	}
	type pool struct{ Subnet string }
	b := struct {
		Name, Driver string
		Internal     bool
		IPAM         struct{ Config []pool }
		Labels       map[string]string
	}{Name: s.Name, Driver: "bridge", Internal: true, Labels: s.Labels}
	b.IPAM.Config = []pool{{s.Subnet}}
	var r struct{ Id string }
	err = c.do(ctx, netCreate, "", nil, js(b), &r)
	return r.Id, err
}

// NetworkList returns every network on the daemon, any scope (the subnet pool needs them all).
func (c *Client) NetworkList(ctx context.Context) (n []Network, err error) {
	return n, c.do(ctx, netList, "", nil, nil, &n)
}

// NetworkInspect returns one network.
func (c *Client) NetworkInspect(ctx context.Context, name string) (n Network, err error) {
	return n, c.do(ctx, netInspect, name, nil, nil, &n)
}

// NetworkConnect attaches a container to a network.
func (c *Client) NetworkConnect(ctx context.Context, network, container string) error {
	if !nameRE.MatchString(container) || strings.Contains(container, "..") {
		return fmt.Errorf("%w: %q", ErrInvalid, container)
	}
	return c.do(ctx, netConnect, network, nil, js(map[string]any{"Container": container}), nil)
}

// NetworkDisconnect force-detaches a container from a network.
func (c *Client) NetworkDisconnect(ctx context.Context, network, container string) error {
	if !nameRE.MatchString(container) || strings.Contains(container, "..") {
		return fmt.Errorf("%w: %q", ErrInvalid, container)
	}
	return c.do(ctx, netDisconnect, network, nil, js(map[string]any{"Container": container, "Force": true}), nil)
}

// NetworkRemove removes a network.
func (c *Client) NetworkRemove(ctx context.Context, name string) error {
	return c.do(ctx, netRemove, name, nil, nil, nil)
}

// VolumeCreate makes a named local volume.
func (c *Client) VolumeCreate(ctx context.Context, name string, labels map[string]string) error {
	if err := validName(machineRE, "volume", name); err != nil {
		return err
	}
	if err := needScope(labels); err != nil {
		return err
	}
	return c.do(ctx, volCreate, "", nil, js(map[string]any{"Name": name, "Labels": labels}), nil)
}

// Volume is a row of the volume list.
type Volume struct {
	Name   string
	Labels map[string]string
}

// VolumeList lists the volumes carrying every given label filter; at least one is required.
func (c *Client) VolumeList(ctx context.Context, labels ...string) ([]Volume, error) {
	if len(labels) == 0 {
		return nil, fmt.Errorf("%w: a label filter is required", ErrInvalid)
	}
	f, _ := json.Marshal(map[string][]string{"label": labels})
	var r struct{ Volumes []Volume }
	err := c.do(ctx, volList, "", url.Values{"filters": {string(f)}}, nil, &r)
	return r.Volumes, err
}

// VolumeRemove removes a named volume.
func (c *Client) VolumeRemove(ctx context.Context, name string) error {
	return c.do(ctx, volRemove, name, nil, nil, nil)
}

// MachineSpec is everything a caller may choose about a machine container. The client builds the
// whole host config itself from 3.11's constants: no field here reaches privileges, capabilities,
// security options, mounts, ports, host entries or the network mode.
type MachineSpec struct {
	Name, Image string // Name matches dojo-*
	Network     string // the machine's own network, matches dojo-m-*
	Volume      string // the /etc state volume, matches dojo-m-*
	Memory      int64  // bytes, swap is set equal
	PidsLimit   int64
	NanoCPUs    int64
	Labels      map[string]string // must carry dojo.scope
	Cmd         []string          // the startup cgroup probe and tests only: machines run the image's own entrypoint
}

var machineCaps = []string{"CHOWN", "DAC_OVERRIDE", "FOWNER", "FSETID", "KILL", "SETGID", "SETUID", "SETPCAP",
	"NET_BIND_SERVICE", "SYS_CHROOT", "AUDIT_WRITE", "SETFCAP"}

// ContainerCreate creates (does not start) a machine container and returns its id.
func (c *Client) ContainerCreate(ctx context.Context, m MachineSpec) (string, error) {
	for _, e := range []error{validName(machineRE, "name", m.Name), validName(machineRE, "network", m.Network),
		validName(machineRE, "volume", m.Volume), validImage(m.Image), needScope(m.Labels)} {
		if e != nil {
			return "", e
		}
	}
	if !within(m.Memory, maxMemory) || !within(m.PidsLimit, maxPids) || !within(m.NanoCPUs, maxNanoCPUs) {
		return "", fmt.Errorf("%w: limits out of range", ErrInvalid)
	}
	type vm struct{ Type, Source, Target string }
	type host struct {
		NetworkMode          string
		CapDrop, CapAdd      []string
		CgroupnsMode         string
		SecurityOpt          []string
		Tmpfs                map[string]string
		Mounts               []vm
		PidsLimit, Memory    int64
		MemorySwap, NanoCpus int64
	}
	b := struct {
		Image      string
		Cmd        []string `json:",omitempty"`
		Env        []string
		Labels     map[string]string
		StopSignal string
		HostConfig host
	}{m.Image, m.Cmd, []string{"container=docker"}, m.Labels, "SIGRTMIN+3", host{
		NetworkMode: m.Network, CapDrop: []string{"ALL"}, CapAdd: machineCaps, CgroupnsMode: "private",
		SecurityOpt: []string{"writable-cgroups=true"},
		Tmpfs:       map[string]string{"/run": "rw,nosuid,nodev,noexec", "/run/lock": "rw,nosuid,nodev,noexec", "/tmp": "rw,nosuid,nodev"},
		Mounts:      []vm{{"volume", m.Volume, "/etc"}},
		PidsLimit:   m.PidsLimit, Memory: m.Memory, MemorySwap: m.Memory, NanoCpus: m.NanoCPUs}}
	var r struct{ Id string }
	err := c.do(ctx, ctrCreate, "", url.Values{"name": {m.Name}}, js(b), &r)
	return r.Id, err
}

// ContainerStart starts a created container.
func (c *Client) ContainerStart(ctx context.Context, id string) error {
	return c.do(ctx, ctrStart, id, nil, nil, nil)
}

// ContainerInfo is the part of an inspect the backend reads.
type ContainerInfo struct {
	ID      string `json:"Id"`
	Created string
	State   struct {
		Running  bool
		Status   string
		ExitCode int
	}
	Config     struct{ Labels map[string]string }
	HostConfig struct {
		Memory, MemorySwap, PidsLimit, NanoCpus int64
	}
	NetworkSettings struct {
		Networks map[string]struct{ IPAddress, NetworkID string }
	}
}

// ContainerInspect returns one container; the runner's self-inspect (R21) is this call on its own id.
func (c *Client) ContainerInspect(ctx context.Context, id string) (ci ContainerInfo, err error) {
	return ci, c.do(ctx, ctrInspect, id, nil, nil, &ci)
}

// Update is the limit set of a container update (R18 re-apply). Zero fields are left out; swap
// follows memory.
type Update struct{ Memory, PidsLimit, NanoCPUs int64 }

// ContainerUpdate changes a running container's limits, within the fixed maxima.
func (c *Client) ContainerUpdate(ctx context.Context, id string, u Update) error {
	if u.Memory < 0 || u.Memory > maxMemory || u.PidsLimit < 0 || u.PidsLimit > maxPids || u.NanoCPUs < 0 || u.NanoCPUs > maxNanoCPUs {
		return fmt.Errorf("%w: limits out of range", ErrInvalid)
	}
	b := map[string]int64{}
	for k, v := range map[string]int64{"Memory": u.Memory, "MemorySwap": u.Memory, "PidsLimit": u.PidsLimit, "NanoCpus": u.NanoCPUs} {
		if v > 0 {
			b[k] = v
		}
	}
	return c.do(ctx, ctrUpdate, id, nil, js(b), nil)
}

// ContainerArchive extracts a tar stream into dir of a container (before start only). The caller
// bounds the stream's size.
func (c *Client) ContainerArchive(ctx context.Context, id, dir string, tar io.Reader) error {
	if !strings.HasPrefix(dir, "/") || strings.Contains(dir, "..") {
		return fmt.Errorf("%w: path %q", ErrInvalid, dir)
	}
	return c.do(ctx, ctrArchive, id, url.Values{"path": {dir}}, tar, nil)
}

// ContainerRemove force-removes a container; its anonymous volumes and named ones stay.
func (c *Client) ContainerRemove(ctx context.Context, id string) error {
	return c.do(ctx, ctrRemove, id, url.Values{"force": {"true"}}, nil, nil)
}

// ListedContainer is a row of the container list.
type ListedContainer struct {
	ID      string `json:"Id"`
	Names   []string
	Created int64
	State   string
	Labels  map[string]string
	// NetworkSettings carries each attached network's address, as the list answers it.
	NetworkSettings struct {
		Networks map[string]struct{ IPAddress, NetworkID string }
	}
}

// ContainerList lists all containers carrying every given label filter ("k" or "k=v"); at least one
// is required, so the runner cannot list beyond its scope.
func (c *Client) ContainerList(ctx context.Context, labels ...string) (l []ListedContainer, err error) {
	if len(labels) == 0 {
		return nil, fmt.Errorf("%w: a label filter is required", ErrInvalid)
	}
	f, _ := json.Marshal(map[string][]string{"label": labels})
	return l, c.do(ctx, ctrList, "", url.Values{"all": {"1"}, "filters": {string(f)}}, nil, &l)
}
