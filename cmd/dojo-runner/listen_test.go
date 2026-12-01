package main

import (
	"strings"
	"testing"

	"github.com/kibanyadev/dojo/internal/runner/docker"
)

type attach = struct{ IPAddress, NetworkID string }

func nw(id string, labels map[string]string) docker.Network {
	return docker.Network{ID: id, Name: "n-" + id, Labels: labels}
}

func TestRunnerAddr(t *testing.T) {
	api := map[string]string{"dojo.network": "runner-api"}
	info := func(m map[string]attach) docker.ContainerInfo {
		var ci docker.ContainerInfo
		ci.NetworkSettings.Networks = m
		return ci
	}
	tests := []struct {
		name    string
		info    docker.ContainerInfo
		nets    []docker.Network
		want    string
		wantErr string
	}{
		{"the labeled network", info(map[string]attach{"runner": {"172.20.0.3", "a"}, "dojo-m-x": {"10.213.0.2", "m"}}),
			[]docker.Network{nw("a", api), nw("m", map[string]string{"dojo.scope": "s"})}, "172.20.0.3", ""},
		{"no labeled network", info(map[string]attach{"default": {"172.20.0.3", "d"}}),
			[]docker.Network{nw("d", nil)}, "", "none"},
		{"label on a network the runner is not on", info(map[string]attach{"default": {"172.20.0.3", "d"}}),
			[]docker.Network{nw("d", nil), nw("a", api)}, "", "none"},
		{"two labeled networks", info(map[string]attach{"r1": {"172.20.0.3", "a"}, "r2": {"172.21.0.3", "b"}}),
			[]docker.Network{nw("a", api), nw("b", api)}, "", "more than one"},
		{"no address", info(map[string]attach{"runner": {"", "a"}}), []docker.Network{nw("a", api)}, "", "no IPv4"},
		{"ipv6 address", info(map[string]attach{"runner": {"fd00::3", "a"}}), []docker.Network{nw("a", api)}, "", "no IPv4"},
		{"wildcard address", info(map[string]attach{"runner": {"0.0.0.0", "a"}}), []docker.Network{nw("a", api)}, "", "no IPv4"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := runnerAddr(tt.info, tt.nets)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Fatalf("got %q, %v; want %q", got, err, tt.want)
			}
		})
	}
}
