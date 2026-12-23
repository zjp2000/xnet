package datapath

import (
	"fmt"
	"net"
	"testing"

	"github.com/vishvananda/netlink"
	"github.com/zjp2000/xnet/internal/subnet"
)

// BenchmarkHostGWPlan is the pre-refactor baseline for pure in-memory planning.
func BenchmarkHostGWPlan(b *testing.B) {
	for _, count := range []int{10, 100, 1000} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			conf := subnet.Config{PodCIDR: "10.0.0.0/8", NodeCIDR: "10.0.0.0/24"}
			peers := make([]HostGWPeer, count)
			for i := range peers {
				peers[i] = HostGWPeer{CIDR: fmt.Sprintf("10.%d.%d.0/24", (i+1)/256, (i+1)%256), IP: net.IPv4(192, 0, byte(i/250), byte(i%250+1))}
			}
			desired, err := hostGWRoutes(conf, 5, peers)
			if err != nil {
				b.Fatal(err)
			}
			changed := append([]netlink.Route(nil), desired...)
			changed[count/2].Gw = net.IPv4(198, 51, 100, 1)
			foreign := append([]netlink.Route(nil), desired...)
			foreign = append(foreign, netlink.Route{Dst: &net.IPNet{IP: net.IPv4(0, 0, 0, 0), Mask: net.CIDRMask(0, 32)}, Protocol: 4})
			b.Run("build", func(b *testing.B) {
				b.ReportAllocs()
				for range b.N {
					routes, err := hostGWRoutes(conf, 5, peers)
					if err != nil || len(routes) != count {
						b.Fatalf("routes=%d, err=%v", len(routes), err)
					}
				}
			})
			for _, tc := range []struct {
				name        string
				current     []netlink.Route
				add, remove int
			}{
				{"initial", nil, count, 0}, {"unchanged", desired, 0, 0},
				{"next-hop-change", changed, 1, 1}, {"foreign-route", foreign, 0, 0},
			} {
				b.Run(tc.name, func(b *testing.B) {
					b.ReportAllocs()
					b.ResetTimer()
					for range b.N {
						add, remove, err := planHostGWRoutes(tc.current, desired)
						if err != nil {
							b.Fatal(err)
						}
						if len(add) != tc.add || len(remove) != tc.remove {
							b.Fatalf("add=%d remove=%d, want %d/%d", len(add), len(remove), tc.add, tc.remove)
						}
					}
				})
			}
		})
	}
}
