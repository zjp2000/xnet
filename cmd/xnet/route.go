package main

import (
	"fmt"
	"net"

	"github.com/containernetworking/cni/pkg/skel"
	"github.com/containernetworking/cni/pkg/types"
	current "github.com/containernetworking/cni/pkg/types/100"
	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/vishvananda/netlink"
)

func configurePodDefaultRoute(args *skel.CmdArgs, result *current.Result) error {
	dst := net.IPNet{IP: net.IPv4zero, Mask: net.CIDRMask(0, 32)}
	err := ns.WithNetNSPath(args.Netns, func(_ ns.NetNS) error {
		link, err := netlink.LinkByName(args.IfName)
		if err != nil {
			return fmt.Errorf("find interface %s: %w", args.IfName, err)
		}
		return netlink.RouteAdd(&netlink.Route{Dst: &dst, LinkIndex: link.Attrs().Index, Scope: netlink.SCOPE_LINK})
	})
	if err != nil {
		return fmt.Errorf("configure Pod default route: %w", err)
	}
	setPodDefaultRoute(result)
	return nil
}

func setPodDefaultRoute(result *current.Result) {
	for _, ipc := range result.IPs {
		ipc.Gateway = nil
	}
	dst := net.IPNet{IP: net.IPv4zero, Mask: net.CIDRMask(0, 32)}
	scope := int(netlink.SCOPE_LINK)
	routes := result.Routes[:0]
	for _, route := range result.Routes {
		if route != nil && isIPv4Default(&route.Dst) {
			continue
		}
		routes = append(routes, route)
	}
	result.Routes = append(routes, &types.Route{Dst: dst, Scope: &scope})
}

func isIPv4Default(dst *net.IPNet) bool {
	if dst == nil {
		return true
	}
	prefix, bits := dst.Mask.Size()
	return dst.IP.To4() != nil && bits == 32 && prefix == 0
}
