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
const gatewayNetworkValue = "gateway"

// errNoNetwork means the runner is on no network with the wanted label value.
var errNoNetwork = errors.New("no network")

// runnerAddr returns the runner's own IPv4 address on the one network labeled dojo.network=runner-api.
// None, or more than one, is an error: the mTLS listener never falls back to a wildcard.
func runnerAddr(self docker.ContainerInfo, nets []docker.Network) (string, error) {
	return labeledAddr(self, nets, runnerNetworkValue)
}

// labeledAddr is the same rule for any value of the dojo.network label (the gateway network uses it, R25).
func labeledAddr(self docker.ContainerInfo, nets []docker.Network, value string) (string, error) {
	labeled := map[string]bool{}
	for _, n := range nets {
		if n.Labels[runnerNetworkLabel] == value {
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
		return "", fmt.Errorf("the runner is on none of the networks labeled %s=%s: %w", runnerNetworkLabel, value, errNoNetwork)
	case 1:
		if ip, err := netip.ParseAddr(addrs[0]); err != nil || !ip.Is4() || ip.IsUnspecified() {
			return "", fmt.Errorf("no IPv4 address on the runner network (got %q)", addrs[0])
		}
		return addrs[0], nil
	}
	return "", errors.New("the runner is on more than one network labeled " + runnerNetworkLabel + "=" + value)
}

// listenRunnerAPI inspects the runner's own container (its hostname is the short container id) and
// listens on its address on the runner network.
func listenRunnerAPI(ctx context.Context, c *docker.Client, port string) (net.Listener, error) {
	return listenLabeled(ctx, c, runnerNetworkValue, port)
}

// listenGateway listens on the runner's address on the gateway network (R25).
func listenGateway(ctx context.Context, c *docker.Client, port string) (net.Listener, error) {
	return listenLabeled(ctx, c, gatewayNetworkValue, port)
}

func listenLabeled(ctx context.Context, c *docker.Client, value, port string) (net.Listener, error) {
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
	ip, err := labeledAddr(self, nets, value)
	if err != nil {
		return nil, err
	}
	var lc net.ListenConfig
	return lc.Listen(ctx, "tcp4", net.JoinHostPort(ip, port))
}
