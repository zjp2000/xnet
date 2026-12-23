package datapath

import (
	"errors"
	"fmt"
	"math/rand"
	"net"
	"strings"
	"testing"

	"github.com/vishvananda/netlink"
	"github.com/zjp2000/xnet/internal/subnet"
)

func TestHostGWPlan(t *testing.T) {
	conf := subnet.Config{PodCIDR: "172.24.0.0/21", NodeCIDR: "172.24.0.0/24"}
	peers := []HostGWPeer{{CIDR: "172.24.1.0/24", IP: net.ParseIP("192.0.2.102")}}
	routes, err := hostGWRoutes(conf, 5, peers)
	if err != nil || len(routes) != 1 {
		t.Fatalf("routes=%v error=%v", routes, err)
	}
	want := routes[0]
	if want.Dst.String() != peers[0].CIDR || !want.Gw.Equal(peers[0].IP) || want.LinkIndex != 5 || want.Protocol != hostGWProtocol {
		t.Fatalf("unexpected desired route: %v", want)
	}
	stale := want
	stale.Gw = net.ParseIP("192.0.2.103")
	foreign := want
	foreign.Protocol = 4
	_, foreign.Dst, _ = net.ParseCIDR("172.24.2.0/24")
	defaultRoute := netlink.Route{Dst: &net.IPNet{IP: net.IPv4zero, Mask: net.CIDRMask(0, 32)}, Protocol: 4}
	for _, tt := range []struct {
		name             string
		current, desired []netlink.Route
		add, remove      int
	}{
		{"initial", nil, routes, 1, 0},
		{"unchanged and preserve external", []netlink.Route{want, foreign, defaultRoute}, routes, 0, 0},
		{"gateway changed", []netlink.Route{stale}, routes, 1, 1},
		{"deleted", []netlink.Route{want}, nil, 0, 1},
		{"duplicate managed route", []netlink.Route{want, want}, routes, 0, 1},
		{"drift repaired", nil, routes, 1, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			add, remove, err := planHostGWRoutes(tt.current, tt.desired)
			if err != nil || len(add) != tt.add || len(remove) != tt.remove {
				t.Fatalf("add=%v remove=%v error=%v", add, remove, err)
			}
			for _, route := range remove {
				if route.Protocol != hostGWProtocol {
					t.Fatalf("would remove foreign route: %v", route)
				}
			}
		})
	}
	for _, prefix := range []string{"172.24.1.0/24", "172.24.1.4/32"} {
		_, foreign.Dst, _ = net.ParseCIDR(prefix)
		if add, remove, err := planHostGWRoutes([]netlink.Route{foreign}, routes); err == nil || len(add)+len(remove) != 0 || !strings.Contains(err.Error(), "conflicts") {
			t.Fatalf("expected zero-write conflict for %s, add=%v remove=%v err=%v", prefix, add, remove, err)
		}
	}
}

func TestHostGWPlanningErrorsDoNotReturnMutations(t *testing.T) {
	conf := subnet.Config{PodCIDR: "172.24.0.0/21", NodeCIDR: "172.24.0.0/24"}
	ip := net.ParseIP("192.0.2.102")
	for _, peers := range [][]HostGWPeer{
		{{CIDR: "172.25.0.0/24", IP: ip}},
		{{CIDR: "172.24.0.128/25", IP: ip}},
		{{CIDR: "172.24.1.0/24", IP: ip}, {CIDR: "172.24.1.0/25", IP: ip}},
		{{CIDR: "172.24.1.0/24", IP: net.ParseIP("172.24.7.2")}},
		{{CIDR: "172.24.1.0/24", IP: net.ParseIP("fd00::1")}},
	} {
		if routes, err := hostGWRoutes(conf, 5, peers); err == nil || len(routes) != 0 {
			t.Fatalf("accepted or returned routes for invalid peers %v: %v, %v", peers, routes, err)
		}
	}
	if add, remove, err := planHostGWRoutes(nil, []netlink.Route{{}}); err == nil || add != nil || remove != nil {
		t.Fatalf("empty desired destination: add=%v remove=%v err=%v", add, remove, err)
	}
}

func TestHostGWApplyFailureReplansFromKernelState(t *testing.T) {
	conf := subnet.Config{PodCIDR: "172.24.0.0/21", NodeCIDR: "172.24.0.0/24"}
	desired, err := hostGWRoutes(conf, 5, []HostGWPeer{{CIDR: "172.24.1.0/24", IP: net.ParseIP("192.0.2.1")}, {CIDR: "172.24.2.0/24", IP: net.ParseIP("192.0.2.2")}})
	if err != nil {
		t.Fatal(err)
	}
	add, remove, err := planHostGWRoutes(nil, desired)
	if err != nil {
		t.Fatal(err)
	}
	kernel := []netlink.Route{}
	attempts := 0
	err = applyHostGWRoutes(add, remove, func(*netlink.Route) error { return nil }, func(route *netlink.Route) error {
		attempts++
		if attempts == 2 {
			return errors.New("injected add failure")
		}
		kernel = append(kernel, *route)
		return nil
	})
	if err == nil {
		t.Fatal("expected a partial add failure")
	}
	add, remove, err = planHostGWRoutes(kernel, desired)
	if err != nil || len(add) != 1 || len(remove) != 0 {
		t.Fatalf("replan add=%d remove=%d err=%v", len(add), len(remove), err)
	}
}

func TestHostGWPlanSortsUnorderedDesired(t *testing.T) {
	conf := subnet.Config{PodCIDR: "172.24.0.0/21", NodeCIDR: "172.24.0.0/24"}
	desired, err := hostGWRoutes(conf, 5, []HostGWPeer{{CIDR: "172.24.1.0/24", IP: net.ParseIP("192.0.2.1")}, {CIDR: "172.24.2.0/24", IP: net.ParseIP("192.0.2.2")}})
	if err != nil {
		t.Fatal(err)
	}
	desired[0], desired[1] = desired[1], desired[0]
	add, remove, err := planHostGWRoutes(nil, desired)
	if err != nil || len(add) != 2 || len(remove) != 0 || routeStart(add[0]) > routeStart(add[1]) {
		t.Fatalf("unordered desired plan: add=%v remove=%v err=%v", add, remove, err)
	}
}

func TestHostGWPlanPreservesDefaultRouteAndReplacesStaleManagedRoute(t *testing.T) {
	conf := subnet.Config{PodCIDR: "172.24.0.0/21", NodeCIDR: "172.24.0.0/24"}
	desired, err := hostGWRoutes(conf, 5, []HostGWPeer{{CIDR: "172.24.1.0/24", IP: net.ParseIP("192.0.2.1")}})
	if err != nil {
		t.Fatal(err)
	}
	defaultRoute := netlink.Route{Dst: &net.IPNet{IP: net.IPv4zero, Mask: net.CIDRMask(0, 32)}, Protocol: 4}
	if add, remove, err := planHostGWRoutes([]netlink.Route{defaultRoute}, desired); err != nil || len(add) != 1 || len(remove) != 0 {
		t.Fatalf("default route conflict: add=%v remove=%v err=%v", add, remove, err)
	}
	_, broadDst, _ := net.ParseCIDR("172.24.0.0/16")
	broad := netlink.Route{Dst: broadDst, Protocol: hostGWProtocol}
	if add, remove, err := planHostGWRoutes([]netlink.Route{broad}, desired); err != nil || len(add) != 1 || len(remove) != 1 {
		t.Fatalf("stale managed route was not replaced: add=%v remove=%v err=%v", add, remove, err)
	}
}

func TestHostGWSortedOverlapAndConflictChecksMatchPairwiseRules(t *testing.T) {
	rng := rand.New(rand.NewSource(42))
	conf := subnet.Config{PodCIDR: "172.24.0.0/16", NodeCIDR: "172.24.0.0/24"}
	for trial := 0; trial < 300; trial++ {
		peers := make([]HostGWPeer, rng.Intn(12))
		for i := range peers {
			prefix := 24 + rng.Intn(9)
			peers[i] = HostGWPeer{CIDR: fmt.Sprintf("172.24.%d.%d/%d", rng.Intn(256), rng.Intn(256), prefix), IP: net.ParseIP("192.0.2.1")}
		}
		all := []*net.IPNet{}
		_, local, _ := net.ParseCIDR(conf.NodeCIDR)
		all = append(all, local)
		wantValid := true
		for _, peer := range peers {
			_, dst, err := net.ParseCIDR(peer.CIDR)
			if err != nil {
				t.Fatal(err)
			}
			for _, previous := range all {
				if previous.Contains(dst.IP) || dst.Contains(previous.IP) {
					wantValid = false
					break
				}
			}
			if !wantValid {
				break
			}
			all = append(all, dst)
		}
		got, err := hostGWRoutes(conf, 5, peers)
		if (err == nil) != wantValid || (!wantValid && len(got) != 0) {
			t.Fatalf("trial %d peers=%v: routes=%d err=%v, want valid=%t", trial, peers, len(got), err, wantValid)
		}
	}

	_, target, _ := net.ParseCIDR("172.24.100.0/24")
	desired := []netlink.Route{{Dst: target}}
	for trial := 0; trial < 300; trial++ {
		bits := rng.Intn(33)
		ip := net.IPv4(172, 24, byte(rng.Intn(256)), byte(rng.Intn(256)))
		_, current, _ := net.ParseCIDR(fmt.Sprintf("%s/%d", ip, bits))
		route := netlink.Route{Dst: current, Protocol: 4}
		want := false
		currentBits, _ := current.Mask.Size()
		targetBits, _ := target.Mask.Size()
		if currentBits >= targetBits && target.Contains(current.IP) {
			want = true
		}
		if got := routeConflicts(route, desired); got != want {
			t.Fatalf("route conflict for %s = %t, want %t", current, got, want)
		}
	}
}

func TestApplyHostGWRoutesStopsAfterDeletionFailure(t *testing.T) {
	want := netlink.Route{}
	calledAdd := false
	err := applyHostGWRoutes([]netlink.Route{want}, []netlink.Route{want}, func(*netlink.Route) error { return errors.New("delete failed") }, func(*netlink.Route) error { calledAdd = true; return nil })
	if err == nil || calledAdd {
		t.Fatalf("err=%v add called=%t", err, calledAdd)
	}
}
