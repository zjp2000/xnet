package datapath

import (
	"cmp"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"sort"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"github.com/zjp2000/xnet/internal/subnet"
)

type HostGWPeer struct {
	Name string
	CIDR string
	IP   net.IP
}

type hostGWRoute struct {
	dst  netip.Prefix
	gw   netip.Addr
	link int
}

func ipv4Prefix(network *net.IPNet) netip.Prefix {
	if network != nil {
		ip, _ := netip.AddrFromSlice(network.IP)
		bits, size := network.Mask.Size()
		if ip = ip.Unmap(); ip.Is4() && size == 32 {
			return netip.PrefixFrom(ip, bits).Masked()
		}
	}
	return netip.Prefix{}
}

func parseRoutePrefix(field, cidr string) (netip.Prefix, error) {
	network, err := subnet.ParseIPv4CIDR(field, cidr)
	if err != nil {
		return netip.Prefix{}, err
	}
	return ipv4Prefix(network), nil
}

func comparePrefix(a, b netip.Prefix) int {
	if n := a.Addr().Compare(b.Addr()); n != 0 {
		return n
	}
	return cmp.Compare(a.Bits(), b.Bits())
}

func hostGWRoutes(conf subnet.Config, local string, link int, peers []HostGWPeer) ([]hostGWRoute, error) {
	cluster, err := parseRoutePrefix("podCIDR", conf.PodCIDR)
	if err != nil {
		return nil, err
	}
	type nodeRange struct {
		dst netip.Prefix
		HostGWPeer
	}
	networks := make([]nodeRange, 0, len(peers)+1)
	add := func(peer HostGWPeer) error {
		dst, err := parseRoutePrefix("nodeCIDR", peer.CIDR)
		if err != nil {
			return fmt.Errorf("node %q: %w", peer.Name, err)
		}
		if dst.Bits() < cluster.Bits() || !cluster.Contains(dst.Addr()) {
			return fmt.Errorf("node %q nodeCIDR %s is outside podCIDR %s", peer.Name, dst, cluster)
		}
		networks = append(networks, nodeRange{dst, peer})
		return nil
	}
	if err := add(HostGWPeer{Name: local, CIDR: conf.NodeCIDR}); err != nil {
		return nil, err
	}
	for _, peer := range peers {
		if err := add(peer); err != nil {
			return nil, err
		}
	}
	slices.SortFunc(networks, func(a, b nodeRange) int {
		if n := comparePrefix(a.dst, b.dst); n != 0 {
			return n
		}
		return cmp.Compare(a.Name, b.Name)
	})
	for i := 1; i < len(networks); i++ {
		a, b := networks[i-1], networks[i]
		if a.dst.Overlaps(b.dst) {
			return nil, fmt.Errorf("overlapping node CIDRs %s (%s) and %s (%s)", a.dst, a.Name, b.dst, b.Name)
		}
	}
	routes := make([]hostGWRoute, 0, len(peers))
	for _, node := range networks {
		if node.IP == nil {
			continue
		}
		gw, _ := netip.AddrFromSlice(node.IP)
		gw = gw.Unmap()
		if !gw.Is4() || !gw.IsGlobalUnicast() || cluster.Contains(gw) {
			return nil, fmt.Errorf("invalid host-gw next hop %v for node %q (%s)", node.IP, node.Name, node.dst)
		}
		routes = append(routes, hostGWRoute{node.dst, gw, link})
	}
	return routes, nil
}

type routeReplacement struct {
	old *netlink.Route
	new hostGWRoute
}

type routePlan struct {
	add     []hostGWRoute
	delete  []*netlink.Route
	replace []routeReplacement
}

// Linux uses zero priority as a wildcard on delete and a single-path selector also
// matches the first hop of ECMP. Only plan deletes whose selectors distinguish siblings.
type deleteSelector struct {
	tos, typ int
	scope    netlink.Scope
	link     int
	gw       netip.Addr
	metric   int
}

func selector(r *netlink.Route) deleteSelector {
	link, gw := r.LinkIndex, r.Gw
	if len(r.MultiPath) > 0 {
		link, gw = r.MultiPath[0].LinkIndex, r.MultiPath[0].Gw
	}
	addr, _ := netip.AddrFromSlice(gw)
	return deleteSelector{r.Tos, r.Type, r.Scope, link, addr.Unmap(), r.Priority}
}

func ordinaryHostGW(r *netlink.Route) bool {
	gw, _ := netip.AddrFromSlice(r.Gw)
	return r.Type == unix.RTN_UNICAST && r.Scope == unix.RT_SCOPE_UNIVERSE && r.Priority == 0 &&
		r.Tos == 0 && r.Realm == 0 && r.LinkIndex > 0 && gw.Unmap().Is4() && r.Src == nil && len(r.MultiPath) == 0 &&
		r.Flags & ^(unix.RTNH_F_LINKDOWN|unix.RTNH_F_DEAD) == 0
}

func managedPrefix(r *netlink.Route) (netip.Prefix, error) {
	if r.Table != unix.RT_TABLE_MAIN || r.Family != unix.AF_INET || r.Dst == nil {
		return netip.Prefix{}, nil
	}
	p := ipv4Prefix(r.Dst)
	if !p.IsValid() && r.Protocol == hostGWProtocol {
		return p, fmt.Errorf("invalid destination for managed host-gw route: %s", r)
	}
	if p.Bits() == 0 {
		return netip.Prefix{}, nil
	}
	return p, nil
}

// desired comes from hostGWRoutes, in numeric order with nonoverlapping destinations.
func planHostGWRoutes(current []netlink.Route, desired []hostGWRoute) (routePlan, error) {
	type matches struct {
		first *netlink.Route
		extra []*netlink.Route
	}
	groups := make(map[netip.Prefix]matches, len(desired))
	for i := range current {
		r := &current[i]
		p, err := managedPrefix(r)
		if err != nil {
			return routePlan{}, err
		}
		if !p.IsValid() {
			continue
		}
		if r.Protocol != hostGWProtocol {
			if routeConflicts(p, desired) {
				return routePlan{}, fmt.Errorf("host-gw route conflicts with existing route %s (protocol %d)", p, r.Protocol)
			}
			continue
		}
		if r.Type == unix.RTN_UNSPEC || r.Scope == unix.RT_SCOPE_NOWHERE {
			return routePlan{}, fmt.Errorf("cannot safely identify managed host-gw route %s (type %d, scope %d)", p, r.Type, r.Scope)
		}
		group := groups[p]
		if group.first == nil {
			group.first = r
		} else {
			group.extra = append(group.extra, r)
		}
		groups[p] = group
	}
	var plan routePlan
	for _, want := range desired {
		group := groups[want.dst]
		delete(groups, want.dst)
		if group.first == nil {
			plan.add = append(plan.add, want)
			continue
		}
		if len(group.extra) == 0 && ordinaryHostGW(group.first) {
			gw, _ := netip.AddrFromSlice(group.first.Gw)
			if gw.Unmap() != want.gw || group.first.LinkIndex != want.link {
				plan.replace = append(plan.replace, routeReplacement{group.first, want})
			}
			continue
		}
		kept, err := plan.removeGroup(want.dst, group.first, group.extra, want)
		if err != nil {
			return routePlan{}, err
		}
		if !kept {
			plan.add = append(plan.add, want)
		}
	}
	for p, group := range groups {
		if _, err := plan.removeGroup(p, group.first, group.extra, hostGWRoute{}); err != nil {
			return routePlan{}, err
		}
	}
	if len(plan.delete) > 1 {
		slices.SortFunc(plan.delete, compareDeletes)
	}
	return plan, nil
}

func (p *routePlan) removeGroup(dst netip.Prefix, first *netlink.Route, extra []*netlink.Route, want hostGWRoute) (bool, error) {
	if len(extra) == 0 {
		p.delete = append(p.delete, first)
		return false, nil
	}
	group := append([]*netlink.Route{first}, extra...)
	counts := make(map[deleteSelector]int)
	headers := make(map[deleteSelector]int)
	for _, r := range group {
		s := selector(r)
		header := s
		header.gw, header.link = netip.Addr{}, 0
		counts[s]++
		headers[header]++
		if s.metric != 0 {
			s.metric, header.metric = 0, 0
			counts[s]++
			headers[header]++
		}
	}
	kept := false
	for _, r := range group {
		s := selector(r)
		if !kept && want.dst.IsValid() && ordinaryHostGW(r) && s.gw == want.gw && s.link == want.link {
			kept = true
			continue
		}
		// Gateway-less routes are only deleted if the header alone distinguishes them.
		n := counts[s]
		if !s.gw.IsValid() || s.link == 0 {
			s.gw, s.link = netip.Addr{}, 0
			n = headers[s]
		}
		if n != 1 {
			return false, fmt.Errorf("ambiguous managed host-gw routes for %s (type %d, scope %d, metric %d, ifindex %d, via %s)", dst, r.Type, r.Scope, r.Priority, r.LinkIndex, r.Gw)
		}
		p.delete = append(p.delete, r)
	}
	return kept, nil
}

func compareDeletes(a, b *netlink.Route) int {
	if n := comparePrefix(ipv4Prefix(a.Dst), ipv4Prefix(b.Dst)); n != 0 {
		return n
	}
	x, y := selector(a), selector(b)
	return cmp.Or(cmp.Compare(x.tos, y.tos), cmp.Compare(x.typ, y.typ), cmp.Compare(x.scope, y.scope),
		cmp.Compare(x.metric, y.metric), cmp.Compare(x.link, y.link), x.gw.Compare(y.gw))
}

func routeConflicts(p netip.Prefix, desired []hostGWRoute) bool {
	i := sort.Search(len(desired), func(i int) bool { return desired[i].dst.Addr().Compare(p.Addr()) > 0 })
	if i == 0 {
		return false
	}
	want := desired[i-1].dst
	return p.Bits() >= want.Bits() && want.Contains(p.Addr())
}
