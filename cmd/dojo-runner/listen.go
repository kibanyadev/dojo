package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"

	"github.com/kibanyadev/dojo/internal/runner/docker"
)

// runnerNetworkLabel marks the compose network the API reaches the runner on (technical design R21).
const runnerNetworkLabel = "dojo.network"
const runnerNetworkValue = "runner-api"

// runnerAddr returns the runner's own IPv4 address on the one network labeled dojo.network=runner-api.
// None, or more than one, is an error: the mTLS listener never falls back to a wildcard.
func runnerAddr(self docker.ContainerInfo, nets []docker.Network) (string, error) {
	labeled := map[string]bool{}
	for _, n := range nets {
		if n.Labels[runnerNetworkLabel] == runnerNetworkValue {
			labeled[n.ID] = true
		}
	}
	var addrs []string
	for _, a := range self.NetworkSettings.Networks {
		if labeled[a.NetworkID] {
			addrs = append(addrs, a.IPAddress)
		}
	}
	switch len(addrs) {
	case 0:
		return "", errors.New("the runner is on none of the networks labeled " + runnerNetworkLabel + "=" + runnerNetworkValue)
	case 1:
		if ip, err := netip.ParseAddr(addrs[0]); err != nil || !ip.Is4() || ip.IsUnspecified() {
			return "", fmt.Errorf("no IPv4 address on the runner network (got %q)", addrs[0])
		}
		return addrs[0], nil
	}
	return "", errors.New("the runner is on more than one network labeled " + runnerNetworkLabel + "=" + runnerNetworkValue)
}

// listenRunnerAPI inspects the runner's own container (its hostname is the short container id) and
// listens on its address on the runner network.
func listenRunnerAPI(ctx context.Context, c *docker.Client, port string) (net.Listener, error) {
	host, err := os.Hostname()
	if err != nil {
		return nil, err
	}
	self, err := c.ContainerInspect(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("self-inspect: %w", err)
	}
	nets, err := c.NetworkList(ctx)
	if err != nil {
		return nil, fmt.Errorf("list networks: %w", err)
	}
	ip, err := runnerAddr(self, nets)
	if err != nil {
		return nil, err
	}
	var lc net.ListenConfig
	return lc.Listen(ctx, "tcp4", net.JoinHostPort(ip, port))
}
