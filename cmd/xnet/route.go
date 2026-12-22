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

func configurePodDefaultRoute(args *skel.CmdArgs, result types.Result) (types.Result, error) {
	res, err := current.NewResultFromResult(result)
	if err != nil {
		return nil, err
	}
	dst := net.IPNet{IP: net.IPv4zero, Mask: net.CIDRMask(0, 32)}
	err = ns.WithNetNSPath(args.Netns, func(_ ns.NetNS) error {
		link, err := netlink.LinkByName(args.IfName)
		if err != nil {
			return err
		}
		return netlink.RouteAdd(&netlink.Route{Dst: &dst, LinkIndex: link.Attrs().Index, Scope: netlink.SCOPE_LINK})
	})
	if err != nil {
		return nil, fmt.Errorf("configure Pod default route: %w", err)
	}
	for _, ipc := range res.IPs {
		ipc.Gateway = nil
	}
	scope := int(netlink.SCOPE_LINK)
	res.Routes = append(res.Routes, &types.Route{Dst: dst, Scope: &scope})
	return res, nil
}
