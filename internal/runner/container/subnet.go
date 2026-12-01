package container

import (
	"encoding/binary"
	"errors"
	"net/netip"

	"github.com/kibanyadev/dojo/internal/runner/docker"
)

// pool is the range machine networks come from (R22); each network is one /29.
var pool = netip.MustParsePrefix("10.213.0.0/16")

// nextSubnet returns the lowest /29 of the pool that no network on the daemon overlaps and that is not in skip.
// Networks of any scope count: Docker refuses an overlap whoever owns it.
func nextSubnet(nets []docker.Network, skip map[netip.Prefix]bool) (string, error) {
	var used []netip.Prefix
	for _, n := range nets {
		for _, c := range n.IPAM.Config {
			if p, err := netip.ParsePrefix(c.Subnet); err == nil && p.Addr().Is4() {
				used = append(used, p)
			}
		}
	}
	base := pool.Addr().As4()
	first := binary.BigEndian.Uint32(base[:])
	for i := uint32(0); i < 1<<(29-16); i++ {
		var b [4]byte
		binary.BigEndian.PutUint32(b[:], first+i*8)
		p := netip.PrefixFrom(netip.AddrFrom4(b), 29)
		if skip[p] || overlapsAny(p, used) {
			continue
		}
		return p.String(), nil
	}
	return "", errors.New("container: the machine subnet pool " + pool.String() + " is full")
}

func overlapsAny(p netip.Prefix, used []netip.Prefix) bool {
	for _, u := range used {
		if u.Overlaps(p) {
			return true
		}
	}
	return false
}
