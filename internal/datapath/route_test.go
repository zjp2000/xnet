package datapath

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"

	"github.com/zjp2000/xnet/internal/subnet"
)

var routeTestConf = subnet.Config{PodCIDR: "172.24.0.0/21", NodeCIDR: "172.24.0.0/24"}

func testRoutes(t *testing.T) []hostGWRoute {
	t.Helper()
	routes, err := hostGWRoutes(routeTestConf, "local", 5, []HostGWPeer{
		{Name: "b", CIDR: "172.24.2.19/24", IP: net.ParseIP("192.0.2.2")},
		{Name: "a", CIDR: "172.24.1.0/24", IP: net.IP{192, 0, 2, 1}},
	})
	if err != nil || len(routes) != 2 || routes[0].dst.String() != "172.24.1.0/24" || routes[1].dst.String() != "172.24.2.0/24" ||
		routes[0].gw.String() != "192.0.2.1" || routes[1].gw.String() != "192.0.2.2" || routes[0].link != 5 {
		t.Fatalf("unordered peer snapshot: %v, %v", routes, err)
	}
	return routes
}

func TestHostGWPlan(t *testing.T) {
	routes := testRoutes(t)[:1]
	want := routes[0].netlinkRoute()
	foreign := want
	foreign.Protocol = 4
	_, foreign.Dst, _ = net.ParseCIDR("172.24.0.0/16")
	def := want
	_, def.Dst, _ = net.ParseCIDR("0.0.0.0/0")
	nilDst := def
	nilDst.Dst = nil
	otherTable, ipv6 := want, want
	otherTable.Table = 123
	ipv6.Family = unix.AF_INET6
	metric, scoped, blackhole, multipath := want, want, want, want
	metric.Priority = 42
	scoped.Scope = unix.RT_SCOPE_LINK
	blackhole.Type, blackhole.Gw, blackhole.LinkIndex = unix.RTN_BLACKHOLE, nil, 0
	multipath.LinkIndex, multipath.Gw = 0, nil
	multipath.MultiPath = []*netlink.NexthopInfo{{LinkIndex: 8, Gw: net.IPv4(192, 0, 2, 8)}, {LinkIndex: 9, Gw: net.IPv4(192, 0, 2, 9), Hops: 1}}
	for _, tc := range []struct {
		name    string
		current []netlink.Route
		desired []hostGWRoute
		add     int
		remove  *netlink.Route
	}{
		{"initial", nil, routes, 1, nil},
		{"unchanged and preserve external", []netlink.Route{want, foreign, def, nilDst, otherTable, ipv6}, routes, 0, nil},
		{"deleted or lost address", []netlink.Route{want, def}, nil, 0, &want},
		{"drift repaired", nil, routes, 1, nil},
		{"metric", []netlink.Route{metric}, routes, 1, &metric},
		{"scope", []netlink.Route{scoped}, routes, 1, &scoped},
		{"type", []netlink.Route{blackhole}, routes, 1, &blackhole},
		{"multipath", []netlink.Route{multipath}, routes, 1, &multipath},
		{"correct and redundant", []netlink.Route{want, metric}, routes, 0, &metric},
		{"redundant and correct", []netlink.Route{metric, want}, routes, 0, &metric},
		{"correct and different multipath", []netlink.Route{want, multipath}, routes, 0, &multipath},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := planHostGWRoutes(tc.current, tc.desired)
			if err != nil || len(p.add) != tc.add || len(p.replace) != 0 ||
				(tc.remove == nil && len(p.delete) != 0) || (tc.remove != nil && (len(p.delete) != 1 || !p.delete[0].Equal(*tc.remove))) {
				t.Fatalf("plan=%+v err=%v, want %d adds and delete %v", p, err, tc.add, tc.remove)
			}
		})
	}
	ambiguous := multipath
	ambiguous.MultiPath = []*netlink.NexthopInfo{{LinkIndex: want.LinkIndex, Gw: want.Gw}, multipath.MultiPath[1]}
	for _, r := range []netlink.Route{want, ambiguous} {
		if p, err := planHostGWRoutes([]netlink.Route{r, want}, routes); err == nil || !strings.Contains(err.Error(), "ambiguous") || !emptyPlan(p) {
			t.Fatalf("indistinguishable routes: plan=%+v err=%v", p, err)
		}
	}
}

func emptyPlan(p routePlan) bool { return len(p.add)+len(p.delete)+len(p.replace) == 0 }

func TestHostGWConflictsDoNotWrite(t *testing.T) {
	desired := testRoutes(t)
	stale := desired[1].netlinkRoute()
	_, stale.Dst, _ = net.ParseCIDR("172.24.3.0/24")
	for _, prefix := range []string{"172.24.1.0/24", "172.24.1.4/32"} {
		foreign := stale
		foreign.Protocol = unix.RTPROT_STATIC
		_, foreign.Dst, _ = net.ParseCIDR(prefix)
		current := []netlink.Route{stale, foreign}
		p, err := planHostGWRoutes(current, desired)
		if err == nil || !emptyPlan(p) || !strings.Contains(err.Error(), "conflicts") {
			t.Fatalf("plan=%+v err=%v", p, err)
		}
		write := func(*netlink.Route) error { t.Fatal("write during conflict"); return nil }
		if err := syncHostGWRoutes(desired, func() ([]netlink.Route, error) { return current, nil }, write, write, write); err == nil {
			t.Fatal("sync accepted conflicting route")
		}
	}
}

func TestHostGWBuildSortsNumerically(t *testing.T) {
	conf := routeTestConf
	conf.PodCIDR = "172.24.0.0/16"
	gw := net.IPv4(192, 0, 2, 1)
	got, err := hostGWRoutes(conf, "local", 5, []HostGWPeer{{"first", "172.24.10.0/24", gw}, {"second", "172.24.2.0/24", gw}})
	if err != nil || len(got) != 2 || got[0].dst.String() != "172.24.2.0/24" || got[1].dst.String() != "172.24.10.0/24" {
		t.Fatalf("numeric order: routes=%v err=%v", got, err)
	}
}

func TestHostGWPlanningErrorsDoNotReturnRoutes(t *testing.T) {
	ip := net.ParseIP("192.0.2.102")
	for _, tc := range []struct {
		peers []HostGWPeer
		want  []string
	}{
		{[]HostGWPeer{{"outside", "172.25.0.0/24", ip}}, []string{"outside", "172.25.0.0/24"}},
		{[]HostGWPeer{{"too wide", "172.24.0.0/20", nil}}, []string{"outside podCIDR"}},
		{[]HostGWPeer{{"overlaps local", "172.24.0.128/25", nil}}, []string{"overlapping", "local", "172.24.0.128/25", "172.24.0.0/24"}},
		{[]HostGWPeer{{"no IP", "bad", nil}}, []string{"no IP", "bad"}},
		{[]HostGWPeer{{"IPv6", "fd00::/96", nil}}, []string{"IPv6", "fd00::/96"}},
		{[]HostGWPeer{{"mapped CIDR", "::ffff:172.24.1.0/120", ip}}, []string{"IPv4 CIDR"}},
		{[]HostGWPeer{{"child", "172.24.1.0/25", nil}, {"parent", "172.24.1.0/24", ip}}, []string{"overlapping", "child", "parent"}},
		{[]HostGWPeer{{"child", "172.24.1.128/25", nil}, {"parent", "172.24.1.0/24", ip}}, []string{"overlapping", "child", "parent"}},
		{[]HostGWPeer{{"first", "172.24.1.3/24", nil}, {"second", "172.24.1.0/24", ip}}, []string{"overlapping", "first", "second"}},
	} {
		routes, err := hostGWRoutes(routeTestConf, "local", 5, tc.peers)
		if err == nil || len(routes) != 0 {
			t.Fatalf("peers=%v routes=%v err=%v", tc.peers, routes, err)
		}
		for _, want := range tc.want {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q lacks %q", err, want)
			}
		}
	}
	for _, gw := range []net.IP{net.IP{}, {192, 0, 2}, net.ParseIP("172.24.7.2"), net.ParseIP("::1"), net.IPv4zero, net.IPv4bcast, net.ParseIP("224.0.0.1"), net.ParseIP("169.254.1.1")} {
		if routes, err := hostGWRoutes(routeTestConf, "local", 5, []HostGWPeer{{"remote", "172.24.1.0/24", gw}}); err == nil || len(routes) != 0 || !strings.Contains(err.Error(), "invalid host-gw next hop") {
			t.Fatalf("gateway=%v routes=%v err=%v", gw, routes, err)
		}
	}
	if routes, err := hostGWRoutes(routeTestConf, "local", 5, []HostGWPeer{{"no IP", "172.24.1.0/24", nil}}); err != nil || len(routes) != 0 {
		t.Fatalf("valid missing-IP peer: routes=%v err=%v", routes, err)
	}
}

func TestHostGWActualOperationsAndReplaceRecheck(t *testing.T) {
	desired := testRoutes(t)
	want := desired[0].netlinkRoute()
	gateway, outlet := want, want
	gateway.Gw = net.IPv4(192, 0, 2, 22)
	outlet.LinkIndex = 6
	foreign := gateway
	foreign.Protocol = unix.RTPROT_STATIC
	for _, tc := range []struct {
		name                string
		initial, recheck    []netlink.Route
		readErr, replaceErr error
		writes              string
		wantErr             bool
	}{
		{"unchanged/adopt", []netlink.Route{want, desired[1].netlinkRoute()}, nil, nil, nil, "", false},
		{"gateway", []netlink.Route{gateway, desired[1].netlinkRoute()}, []netlink.Route{gateway}, nil, nil, "replace", false},
		{"outlet", []netlink.Route{outlet, desired[1].netlinkRoute()}, []netlink.Route{outlet}, nil, nil, "replace", false},
		{"disappeared", []netlink.Route{gateway}, nil, nil, nil, "", true},
		{"ownership changed", []netlink.Route{gateway}, []netlink.Route{foreign}, nil, nil, "", true},
		{"foreign alias", []netlink.Route{gateway}, []netlink.Route{gateway, foreign}, nil, nil, "", true},
		{"owned alias", []netlink.Route{gateway}, []netlink.Route{gateway, gateway}, nil, nil, "", true},
		{"state changed", []netlink.Route{gateway}, []netlink.Route{outlet}, nil, nil, "", true},
		{"read error", []netlink.Route{gateway}, nil, unix.EIO, nil, "", true},
		{"replace error", []netlink.Route{gateway}, []netlink.Route{gateway}, nil, unix.EPERM, "replace", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reads := 0
			var writes []string
			read := func() ([]netlink.Route, error) {
				reads++
				if reads == 1 {
					return tc.initial, nil
				}
				return tc.recheck, tc.readErr
			}
			log := func(op string, fail error) routeWriter {
				return func(r *netlink.Route) error {
					writes = append(writes, op)
					if op == "replace" && !r.Equal(want) {
						t.Fatalf("replacement = %s, want %s", r, want)
					}
					return fail
				}
			}
			err := syncHostGWRoutes(desired, read, log("delete", nil), log("replace", tc.replaceErr), log("add", nil))
			if (err != nil) != tc.wantErr || strings.Join(writes, ",") != tc.writes ||
				(tc.readErr != nil && !errors.Is(err, tc.readErr)) || (tc.replaceErr != nil && !errors.Is(err, tc.replaceErr)) {
				t.Fatalf("writes=%v reads=%d err=%v", writes, reads, err)
			}
		})
	}
}

func TestHostGWApplyFailureReplansFromKernelState(t *testing.T) {
	desired := testRoutes(t)
	stale := desired[0].netlinkRoute()
	_, stale.Dst, _ = net.ParseCIDR("172.24.3.0/24")
	kernel := []netlink.Route{desired[0].netlinkRoute(), stale}
	kernel[0].Gw = net.IPv4(192, 0, 2, 42)
	read := func() ([]netlink.Route, error) { return slices.Clone(kernel), nil }
	var writes []string
	del := func(r *netlink.Route) error {
		writes = append(writes, "delete")
		if !r.Equal(stale) {
			t.Fatalf("delete = %s", r)
		}
		kernel = kernel[:1]
		return nil
	}
	replace := func(r *netlink.Route) error { writes = append(writes, "replace"); kernel[0] = *r; return nil }
	add := func(r *netlink.Route) error {
		writes = append(writes, "add")
		kernel = append(kernel, *r) // another writer raced with RouteAdd
		return unix.EEXIST
	}
	if err := syncHostGWRoutes(desired, read, del, replace, add); !errors.Is(err, unix.EEXIST) || !slices.Equal(writes, []string{"delete", "replace", "add"}) {
		t.Fatalf("writes=%v err=%v", writes, err)
	}
	write := func(*netlink.Route) error { t.Fatal("unexpected write after replan"); return nil }
	if err := syncHostGWRoutes(desired, read, write, write, write); err != nil {
		t.Fatal(err)
	}
	kernel = kernel[:1]
	if err := syncHostGWRoutes(desired, read, write, write, func(r *netlink.Route) error { kernel = append(kernel, *r); return nil }); err != nil || len(kernel) != 2 {
		t.Fatalf("manual delete repaired: routes=%v err=%v", kernel, err)
	}
}

func TestHostGWPartialAddFailureRepairsOnlyMissingRoute(t *testing.T) {
	desired := testRoutes(t)
	var kernel []netlink.Route
	read := func() ([]netlink.Route, error) { return slices.Clone(kernel), nil }
	noWrite := func(*netlink.Route) error { t.Fatal("unexpected delete or replace"); return nil }
	err := syncHostGWRoutes(desired, read, noWrite, noWrite, func(r *netlink.Route) error {
		if len(kernel) != 0 {
			return unix.EIO
		}
		kernel = append(kernel, *r)
		return nil
	})
	if !errors.Is(err, unix.EIO) || len(kernel) != 1 {
		t.Fatalf("partial state=%v err=%v", kernel, err)
	}
	if err := syncHostGWRoutes(desired, read, noWrite, noWrite, func(r *netlink.Route) error {
		if want := desired[1].netlinkRoute(); !r.Equal(want) {
			t.Fatalf("retry add=%v want %v", r, want)
		}
		kernel = append(kernel, *r)
		return nil
	}); err != nil || len(kernel) != 2 {
		t.Fatalf("retry state=%v err=%v", kernel, err)
	}
}

func TestApplyHostGWRoutesStopsAfterDeletionFailure(t *testing.T) {
	want := testRoutes(t)[0]
	r := want.netlinkRoute()
	p := routePlan{add: []hostGWRoute{want}, delete: []*netlink.Route{&r, &r}, replace: []routeReplacement{{&r, want}}}
	writes := 0
	write := func(*netlink.Route) error { t.Fatal("later write after failed delete"); return nil }
	failure := unix.EPERM
	err := applyHostGWRoutes(p, nil, func(*netlink.Route) error {
		writes++
		if writes == 1 {
			return unix.ESRCH
		}
		return failure
	}, write, write)
	if !errors.Is(err, failure) || errors.Is(err, unix.ESRCH) || writes != 2 {
		t.Fatalf("delete writes=%d err=%v", writes, err)
	}
}

func TestCleanHostGWRoutesVerifiesAndPreservesOtherRoutes(t *testing.T) {
	owned := testRoutes(t)[0].netlinkRoute()
	foreign, def, otherTable := owned, owned, owned
	foreign.Protocol, def.Dst, otherTable.Table = unix.RTPROT_STATIC, nil, 101
	kernel := []netlink.Route{owned, foreign, def, otherTable}
	read := func() ([]netlink.Route, error) { return slices.Clone(kernel), nil }
	writes := 0
	for range 2 {
		if err := cleanHostGWRoutes(read, func(r *netlink.Route) error {
			writes++
			if !r.Equal(owned) {
				t.Fatalf("incorrect deletion %s", r)
			}
			kernel = kernel[1:]
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if writes != 1 || len(kernel) != 3 {
		t.Fatalf("writes=%d kernel=%v", writes, kernel)
	}
	kernel = []netlink.Route{owned}
	for _, deletion := range []error{unix.ESRCH, unix.EPERM} {
		err := cleanHostGWRoutes(read, func(*netlink.Route) error { return deletion })
		if err == nil || !strings.Contains(err.Error(), "remain") || (deletion == unix.EPERM && !errors.Is(err, deletion)) {
			t.Fatalf("outstanding route after %v: %v", deletion, err)
		}
	}
	for _, failAt := range []int{1, 2} {
		calls := 0
		if err := cleanHostGWRoutes(func() ([]netlink.Route, error) {
			calls++
			if calls == failAt {
				return nil, unix.EIO
			}
			return nil, nil
		}, nil); !errors.Is(err, unix.EIO) {
			t.Fatal(err)
		}
	}
}

func TestDecodeMainRouteRejectsUnsupportedManagedAttributes(t *testing.T) {
	h := nl.RtMsg{RtMsg: unix.RtMsg{Family: unix.AF_INET, Table: unix.RT_TABLE_MAIN, Dst_len: 24, Type: unix.RTN_UNICAST, Protocol: uint8(hostGWProtocol)}}
	appendAttr := func(msg []byte, typ int, value []byte) []byte {
		return append(msg, nl.NewRtAttr(typ, value).Serialize()...)
	}
	msg := appendAttr(slices.Clone(h.Serialize()), unix.RTA_DST, []byte{10, 0, 1, 0})
	const rtaNHID = 30 // linux/rtnetlink.h; not exposed by this x/sys version.
	msg = appendAttr(msg, rtaNHID, binary.NativeEndian.AppendUint32(nil, 12))
	if _, err := decodeMainRoute(msg); err == nil || !strings.Contains(err.Error(), "10.0.1.0/24") {
		t.Fatal(err)
	}
	msg[5] = unix.RTPROT_STATIC
	if r, err := decodeMainRoute(msg); err != nil || r.Dst.String() != "10.0.1.0/24" {
		t.Fatalf("foreign route=%v err=%v", r, err)
	}
	h.Dst_len = 0
	if r, err := decodeMainRoute(h.Serialize()); err != nil || r.Dst != nil {
		t.Fatalf("default route=%v err=%v", r, err)
	}
}

func TestHostGWSortedOverlapAndConflictChecksMatchPairwiseRules(t *testing.T) {
	rng := rand.New(rand.NewSource(42))
	conf := subnet.Config{PodCIDR: "172.24.0.0/16", NodeCIDR: "172.24.0.0/24"}
	for trial := range 300 {
		peers := make([]HostGWPeer, rng.Intn(12))
		for i := range peers {
			peers[i] = HostGWPeer{CIDR: fmt.Sprintf("172.24.%d.%d/%d", rng.Intn(256), rng.Intn(256), 24+rng.Intn(9)), IP: net.ParseIP("192.0.2.1")}
		}
		_, local, _ := net.ParseCIDR(conf.NodeCIDR)
		all := []*net.IPNet{local}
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
			all = append(all, dst)
		}
		got, err := hostGWRoutes(conf, "local", 5, peers)
		if (err == nil) != wantValid || (!wantValid && len(got) != 0) {
			t.Fatalf("trial %d peers=%v: routes=%d err=%v, want valid=%t", trial, peers, len(got), err, wantValid)
		}
		for range 10 {
			p := netip.PrefixFrom(netip.AddrFrom4([4]byte{172, 24, byte(rng.Intn(256)), byte(rng.Intn(256))}), rng.Intn(33)).Masked()
			want := false
			for _, r := range got {
				if p.Bits() >= r.dst.Bits() && r.dst.Contains(p.Addr()) {
					want = true
					break
				}
			}
			if conflict := routeConflicts(p, got); conflict != want {
				t.Fatalf("conflict for %s = %t, want %t", p, conflict, want)
			}
		}
	}
}
