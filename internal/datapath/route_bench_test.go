package datapath

import (
	"fmt"
	"net"
	"testing"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"github.com/zjp2000/xnet/internal/subnet"
)

// BenchmarkHostGWPlan measures the in-memory datapath build and plan separately.
func BenchmarkHostGWPlan(b *testing.B) {
	for _, count := range []int{100, 1000, 5000} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			conf := subnet.Config{PodCIDR: "10.0.0.0/8", NodeCIDR: "10.0.0.0/24"}
			peers := make([]HostGWPeer, count)
			for i := range peers {
				peers[i] = HostGWPeer{Name: fmt.Sprint(i), CIDR: fmt.Sprintf("10.%d.%d.0/24", (i+1)/256, (i+1)%256), IP: net.IPv4(192, 0, byte(i/250), byte(i%250+1))}
			}
			desired, err := hostGWRoutes(conf, "local", 5, peers)
			if err != nil {
				b.Fatal(err)
			}
			current := make([]netlink.Route, len(desired))
			for i, route := range desired {
				current[i] = route.netlinkRoute()
			}
			changed := append([]netlink.Route(nil), current...)
			changed[count/2].Gw = net.IPv4(198, 51, 100, 1)
			foreign := append([]netlink.Route(nil), current...)
			foreign = append(foreign, netlink.Route{Dst: &net.IPNet{IP: net.IPv4(0, 0, 0, 0), Mask: net.CIDRMask(0, 32)}, Protocol: 4, Family: unix.AF_INET, Table: unix.RT_TABLE_MAIN})
			manyForeign := append([]netlink.Route(nil), current...)
			for i := range 10000 {
				manyForeign = append(manyForeign, netlink.Route{Dst: &net.IPNet{IP: net.IPv4(198, 18, byte(i/256), byte(i)), Mask: net.CIDRMask(32, 32)}, Protocol: 4, Family: unix.AF_INET, Table: unix.RT_TABLE_MAIN})
			}
			b.Run("build", func(b *testing.B) {
				b.ReportAllocs()
				for range b.N {
					routes, err := hostGWRoutes(conf, "local", 5, peers)
					if err != nil || len(routes) != count {
						b.Fatalf("routes=%d, err=%v", len(routes), err)
					}
				}
			})
			for _, tc := range []struct {
				name                 string
				current              []netlink.Route
				wanted               []hostGWRoute
				add, remove, replace int
			}{
				{"initial", nil, desired, count, 0, 0}, {"unchanged", current, desired, 0, 0, 0},
				{"next-hop-change", changed, desired, 0, 0, 1}, {"foreign-route", foreign, desired, 0, 0, 0},
				{"node-deleted", current, desired[:count-1], 0, 1, 0}, {"many-foreign", manyForeign, desired, 0, 0, 0},
			} {
				b.Run(tc.name, func(b *testing.B) {
					b.ReportAllocs()
					b.ResetTimer()
					for range b.N {
						plan, err := planHostGWRoutes(tc.current, tc.wanted)
						if err != nil {
							b.Fatal(err)
						}
						if len(plan.add) != tc.add || len(plan.delete) != tc.remove || len(plan.replace) != tc.replace {
							b.Fatalf("add/delete/replace = %d/%d/%d, want %d/%d/%d", len(plan.add), len(plan.delete), len(plan.replace), tc.add, tc.remove, tc.replace)
						}
					}
				})
			}
		})
	}
}
