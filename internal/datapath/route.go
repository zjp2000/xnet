package datapath

import (
	"errors"
	"fmt"
	"net"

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
	networks := []*net.IPNet{localNet}
	var routes []netlink.Route
	for _, peer := range peers {
		dst, err := subnet.ParseIPv4CIDR("remote nodeCIDR", peer.CIDR)
		if err != nil {
			return nil, err
		}
		bits, _ := dst.Mask.Size()
		if bits < podBits || !podNet.Contains(dst.IP) {
			return nil, fmt.Errorf("remote nodeCIDR %s is outside podCIDR %s", dst, podNet)
		}
		for _, n := range networks {
			if n.Contains(dst.IP) || dst.Contains(n.IP) {
				return nil, fmt.Errorf("overlapping node CIDRs %s and %s", dst, n)
			}
		}
		gw := peer.IP.To4()
		if gw == nil || !gw.IsGlobalUnicast() || podNet.Contains(gw) {
			return nil, fmt.Errorf("invalid host-gw next hop %s for %s", peer.IP, dst)
		}
		networks = append(networks, dst)
		routes = append(routes, netlink.Route{
			Dst: dst, Gw: gw, LinkIndex: linkIndex, Protocol: hostGWProtocol,
			Table: unix.RT_TABLE_MAIN, Type: unix.RTN_UNICAST, Family: unix.AF_INET,
		})
	}
	return routes, nil
}

func planHostGWRoutes(current, desired []netlink.Route) (add, remove []netlink.Route, err error) {
	pending := make(map[string]netlink.Route, len(desired))
	for _, route := range desired {
		pending[route.Dst.String()] = route
	}
	for _, route := range current {
		if route.Protocol != hostGWProtocol {
			if route.Dst != nil {
				for _, want := range desired {
					bits, _ := route.Dst.Mask.Size()
					wantBits, _ := want.Dst.Mask.Size()
					if bits >= wantBits && want.Dst.Contains(route.Dst.IP) {
						return nil, nil, fmt.Errorf("host-gw route %s conflicts with existing route %s (protocol %d)", want.Dst, route.Dst, route.Protocol)
					}
				}
			}
			continue
		}
		key := route.Dst.String()
		want, ok := pending[key]
		if ok && route.LinkIndex == want.LinkIndex && route.Gw.Equal(want.Gw) && route.Priority == 0 &&
			route.Scope == want.Scope && route.Type == want.Type && len(route.MultiPath) == 0 {
			delete(pending, key)
			continue
		}
		remove = append(remove, route)
	}
	for _, route := range pending {
		add = append(add, route)
	}
	return add, remove, nil
}

func SyncHostGWRoutes(conf subnet.Config, peers []HostGWPeer) error {
	master, err := netlink.LinkByName(conf.Master.Master)
	if err != nil {
		return fmt.Errorf("find host-gw master %q: %w", conf.Master.Master, err)
	}
	// RouteAdd validates that each next hop is directly reachable through this interface.
	desired, err := hostGWRoutes(conf, master.Attrs().Index, peers)
	if err != nil {
		return err
	}
	return syncHostGWRoutes(desired)
}

func CleanHostGWRoutes() error {
	return syncHostGWRoutes(nil)
}

func syncHostGWRoutes(desired []netlink.Route) error {
	current, err := netlink.RouteListFiltered(netlink.FAMILY_V4, &netlink.Route{Table: unix.RT_TABLE_MAIN}, netlink.RT_FILTER_TABLE)
	if err != nil {
		return fmt.Errorf("list main routing table: %w", err)
	}
	add, remove, err := planHostGWRoutes(current, desired)
	if err != nil {
		return err
	}
	for _, route := range remove {
		if delErr := netlink.RouteDel(&route); delErr != nil && !errors.Is(delErr, unix.ESRCH) {
			err = errors.Join(err, fmt.Errorf("delete host-gw route %s: %w", route, delErr))
		}
	}
	if err != nil {
		return err
	}
	for _, route := range add {
		// Never replace a route inserted by another network component since the list operation.
		if err := netlink.RouteAdd(&route); err != nil {
			return fmt.Errorf("add host-gw route %s: %w", route, err)
		}
	}
	return nil
}
