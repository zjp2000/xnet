package datapath

import (
	"net"
	"strings"
	"testing"

	"github.com/vishvananda/netlink"

	"github.com/zjp2000/xnet/internal/subnet"
)

func TestHostGWPlan(t *testing.T) {
	conf := subnet.Config{PodCIDR: "172.24.0.0/21", NodeCIDR: "172.24.0.0/24"}
	peer := HostGWPeer{CIDR: "172.24.1.0/24", IP: net.ParseIP("192.168.20.102")}
	routes, err := hostGWRoutes(conf, 5, []HostGWPeer{peer})
	if err != nil || len(routes) != 1 {
		t.Fatalf("routes=%v error=%v", routes, err)
	}
	want := routes[0]
	if want.Dst.String() != peer.CIDR || !want.Gw.Equal(peer.IP) || want.LinkIndex != 5 || want.Protocol != hostGWProtocol {
		t.Fatalf("unexpected desired route: %v", want)
	}
	stale := want
	stale.Gw = net.ParseIP("192.168.20.103")
	foreign := want
	foreign.Protocol = 4 // static route
	_, foreign.Dst, _ = net.ParseCIDR("172.24.2.0/24")
	for _, tt := range []struct {
		name             string
		current, desired []netlink.Route
		add, remove      int
	}{
		{"initial", nil, routes, 1, 0},
		{"unchanged", []netlink.Route{want, foreign}, routes, 0, 0},
		{"gateway changed", []netlink.Route{stale, foreign}, routes, 1, 1},
		{"deleted", []netlink.Route{want, foreign}, nil, 0, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			add, remove, err := planHostGWRoutes(tt.current, tt.desired)
			if err != nil || len(add) != tt.add || len(remove) != tt.remove {
				t.Fatalf("add=%v remove=%v error=%v", add, remove, err)
			}
			if len(remove) != 0 && remove[0].Protocol != hostGWProtocol {
				t.Fatalf("would remove foreign route: %v", remove[0])
			}
		})
	}
	for _, prefix := range []string{"172.24.1.0/24", "172.24.1.4/32"} {
		_, foreign.Dst, _ = net.ParseCIDR(prefix)
		if _, _, err := planHostGWRoutes([]netlink.Route{foreign}, routes); err == nil || !strings.Contains(err.Error(), "conflicts") {
			t.Fatalf("expected route conflict with %s, got %v", prefix, err)
		}
	}
}

func TestHostGWRejectsInvalidPeers(t *testing.T) {
	conf := subnet.Config{PodCIDR: "172.24.0.0/21", NodeCIDR: "172.24.0.0/24"}
	ip := net.ParseIP("192.168.20.102")
	for _, tt := range [][]HostGWPeer{
		{{CIDR: "172.25.0.0/24", IP: ip}},
		{{CIDR: "172.24.0.128/25", IP: ip}},
		{{CIDR: "172.24.1.0/24", IP: ip}, {CIDR: "172.24.1.0/25", IP: ip}},
		{{CIDR: "172.24.1.0/24", IP: net.ParseIP("172.24.7.2")}},
		{{CIDR: "172.24.1.0/24", IP: net.ParseIP("fd00::1")}},
	} {
		if _, err := hostGWRoutes(conf, 5, tt); err == nil {
			t.Fatalf("accepted invalid peers: %v", tt)
		}
	}
}
