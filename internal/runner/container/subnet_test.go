package container

import (
	"net/netip"
	"testing"

	"github.com/kibanyadev/dojo/internal/runner/docker"
)

func netWith(subnets ...string) docker.Network {
	var n docker.Network
	for _, s := range subnets {
		n.IPAM.Config = append(n.IPAM.Config, struct{ Subnet, Gateway string }{Subnet: s})
	}
	return n
}

func TestNextSubnet(t *testing.T) {
	tests := []struct {
		name    string
		nets    []docker.Network
		skip    []string
		want    string
		wantErr bool
	}{
		{"empty daemon", nil, nil, "10.213.0.0/29", false},
		{"first taken", []docker.Network{netWith("10.213.0.0/29")}, nil, "10.213.0.8/29", false},
		{"a gap is filled", []docker.Network{netWith("10.213.0.0/29"), netWith("10.213.0.16/29")}, nil, "10.213.0.8/29", false},
		{"a wider network blocks its range", []docker.Network{netWith("10.213.0.0/24")}, nil, "10.213.1.0/29", false},
		{"a narrower one blocks its /29", []docker.Network{netWith("10.213.0.4/30")}, nil, "10.213.0.8/29", false},
		{"other ranges and v6 are ignored", []docker.Network{netWith("172.18.0.0/16", "fd00::/64", "junk"), {}}, nil, "10.213.0.0/29", false},
		{"skipped after an overlap", nil, []string{"10.213.0.0/29", "10.213.0.8/29"}, "10.213.0.16/29", false},
		{"pool full", []docker.Network{netWith("10.213.0.0/16")}, nil, "", true},
		{"pool full by a covering /8", []docker.Network{netWith("10.0.0.0/8")}, nil, "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			skip := map[netip.Prefix]bool{}
			for _, s := range tt.skip {
				skip[netip.MustParsePrefix(s)] = true
			}
			got, err := nextSubnet(tt.nets, skip)
			if (err != nil) != tt.wantErr || got != tt.want {
				t.Fatalf("got %q, %v; want %q (err %v)", got, err, tt.want, tt.wantErr)
			}
		})
	}
}
