package datapath

import (
	"errors"
	"fmt"
	"net"
	"sort"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"github.com/zjp2000/xnet/internal/subnet"
)

// XNet reserves protocol 200 in the main routing table to recognize host-gw routes after restart.
const hostGWProtocol netlink.RouteProtocol = 200

type HostGWPeer struct {
	CIDR string
	IP   net.IP
}

func ipv4Number(ip net.IP) uint32 {
	ip = ip.To4()
	return uint32(ip[0])<<24 | uint32(ip[1])<<16 | uint32(ip[2])<<8 | uint32(ip[3])
}

func hostGWRoutes(conf subnet.Config, linkIndex int, peers []HostGWPeer) ([]netlink.Route, error) {
	podNet, err := subnet.ParseIPv4CIDR("podCIDR", conf.PodCIDR)
	if err != nil {
		return nil, err
	}
	localNet, err := subnet.ParseIPv4CIDR("nodeCIDR", conf.NodeCIDR)
	if err != nil {
		return nil, err
	}
	podBits, _ := podNet.Mask.Size()
	type peerRoute struct {
		network    *net.IPNet
		start, end uint32
		ip         net.IP
		local      bool
	}
	networks := make([]peerRoute, 0, len(peers)+1)
	localStart := ipv4Number(localNet.IP)
	localMask := ipv4Number(net.IP(localNet.Mask))
	networks = append(networks, peerRoute{network: localNet, start: localStart, end: localStart | ^localMask, local: true})
	for _, peer := range peers {
		dst, err := subnet.ParseIPv4CIDR("remote nodeCIDR", peer.CIDR)
		if err != nil {
			return nil, err
		}
		bits, _ := dst.Mask.Size()
		if bits < podBits || !podNet.Contains(dst.IP) {
			return nil, fmt.Errorf("remote nodeCIDR %s is outside podCIDR %s", dst, podNet)
		}
		gw := peer.IP.To4()
		if gw == nil || !gw.IsGlobalUnicast() || podNet.Contains(gw) {
			return nil, fmt.Errorf("invalid host-gw next hop %s for %s", peer.IP, dst)
		}
		start, mask := ipv4Number(dst.IP), ipv4Number(net.IP(dst.Mask))
		networks = append(networks, peerRoute{network: dst, start: start, end: start | ^mask, ip: gw})
	}
	sort.Slice(networks, func(i, j int) bool { return networks[i].start < networks[j].start })
	for i := 1; i < len(networks); i++ {
		if networks[i].start <= networks[i-1].end {
			return nil, fmt.Errorf("overlapping node CIDRs %s and %s", networks[i-1].network, networks[i].network)
		}
	}
	routes := make([]netlink.Route, 0, len(peers))
	for _, peer := range networks {
		if peer.local {
			continue
		}
		routes = append(routes, netlink.Route{Dst: peer.network, Gw: peer.ip, LinkIndex: linkIndex, Protocol: hostGWProtocol, Table: unix.RT_TABLE_MAIN, Type: unix.RTN_UNICAST, Family: unix.AF_INET})
	}
	return routes, nil
}

type hostGWRouteKey struct {
	start uint32
	bits  uint8
}

func hostGWRouteKeyFor(route netlink.Route) hostGWRouteKey {
	bits, _ := route.Dst.Mask.Size()
	return hostGWRouteKey{routeStart(route), uint8(bits)}
}

func planHostGWRoutes(current, desired []netlink.Route) (add, remove []netlink.Route, err error) {
	wants := make(map[hostGWRouteKey]netlink.Route, len(desired))
	ordered := desired
	for i := 1; i < len(desired); i++ {
		if routeStart(desired[i-1]) > routeStart(desired[i]) {
			ordered = append([]netlink.Route(nil), desired...)
			sort.Slice(ordered, func(i, j int) bool { return routeStart(ordered[i]) < routeStart(ordered[j]) })
			break
		}
	}
	for _, route := range ordered {
		if route.Dst == nil {
			return nil, nil, errors.New("desired host-gw route has empty destination")
		}
		if _, bits := route.Dst.Mask.Size(); bits != 32 || len(route.Dst.IP.To4()) != net.IPv4len {
			return nil, nil, fmt.Errorf("invalid host-gw route destination %v", route.Dst)
		}
		wants[hostGWRouteKeyFor(route)] = route
	}
	for _, route := range current {
		if route.Dst == nil {
			continue
		}
		_, maskBits := route.Dst.Mask.Size()
		if maskBits != 32 || len(route.Dst.IP.To4()) != net.IPv4len {
			continue
		}
		if route.Protocol != hostGWProtocol {
			if routeConflicts(route, ordered) {
				return nil, nil, fmt.Errorf("host-gw route conflicts with existing route %s (protocol %d)", route.Dst, route.Protocol)
			}
			continue
		}
		key := hostGWRouteKeyFor(route)
		want, ok := wants[key]
		if ok && route.LinkIndex == want.LinkIndex && route.Gw.Equal(want.Gw) && route.Priority == 0 && route.Scope == want.Scope && route.Type == want.Type && len(route.MultiPath) == 0 {
			delete(wants, key)
			continue
		}
		remove = append(remove, route)
	}
	for _, route := range ordered {
		if _, ok := wants[hostGWRouteKeyFor(route)]; ok {
			add = append(add, route)
		}
	}
	return add, remove, nil
}

func routeStart(route netlink.Route) uint32 {
	if route.Dst == nil || len(route.Dst.IP.To4()) != net.IPv4len {
		return 0
	}
	return ipv4Number(route.Dst.IP.Mask(route.Dst.Mask))
}

func routeConflicts(route netlink.Route, desired []netlink.Route) bool {
	if route.Dst == nil {
		return false
	}
	bits, maskBits := route.Dst.Mask.Size()
	if maskBits != 32 || len(desired) == 0 {
		return false
	}
	ip := routeStart(route)
	i := sort.Search(len(desired), func(i int) bool { return routeStart(desired[i]) > ip })
	if i > 0 {
		want := desired[i-1]
		wantBits, _ := want.Dst.Mask.Size()
		if bits >= wantBits && want.Dst.Contains(route.Dst.IP) {
			return true
		}
	}
	return false
}

func desiredHostGWRoutes(conf subnet.Config, peers []HostGWPeer) ([]netlink.Route, error) {
	master, err := netlink.LinkByName(conf.MasterInterface)
	if err != nil {
		return nil, fmt.Errorf("find host-gw master %q: %w", conf.MasterInterface, err)
	}
	return hostGWRoutes(conf, master.Attrs().Index, peers)
}

func SyncHostGWRoutes(conf subnet.Config, peers []HostGWPeer) error {
	desired, err := desiredHostGWRoutes(conf, peers)
	if err != nil {
		return err
	}
	return syncHostGWRoutes(desired)
}

func CleanHostGWRoutes() error { return syncHostGWRoutes(nil) }

func syncHostGWRoutes(desired []netlink.Route) error {
	current, err := netlink.RouteListFiltered(netlink.FAMILY_V4, &netlink.Route{Table: unix.RT_TABLE_MAIN}, netlink.RT_FILTER_TABLE)
	if err != nil {
		return fmt.Errorf("list main routing table: %w", err)
	}
	add, remove, err := planHostGWRoutes(current, desired)
	if err != nil {
		return err
	}
	return applyHostGWRoutes(add, remove, netlink.RouteDel, netlink.RouteAdd)
}

func applyHostGWRoutes(add, remove []netlink.Route, del, addRoute func(*netlink.Route) error) error {
	var deleteErr error
	for _, route := range remove {
		if err := del(&route); err != nil && !errors.Is(err, unix.ESRCH) {
			deleteErr = errors.Join(deleteErr, fmt.Errorf("delete host-gw route %s: %w", route, err))
		}
	}
	if deleteErr != nil {
		return deleteErr
	}
	for _, route := range add {
		if err := addRoute(&route); err != nil {
			return fmt.Errorf("add host-gw route %s: %w", route, err)
		}
	}
	return nil
}
