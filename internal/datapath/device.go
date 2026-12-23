package datapath

import (
	"context"
	"errors"
	"fmt"
	"net"
	"syscall"

	"github.com/containernetworking/plugins/pkg/ip"
	"github.com/vishvananda/netlink"

	"github.com/zjp2000/xnet/internal/subnet"
)

const deviceName = "xnet"

func cleanDevice() error {
	link, err := netlink.LinkByName(deviceName)
	var notFound netlink.LinkNotFoundError
	if errors.As(err, &notFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("find %s device: %w", deviceName, err)
	}
	ipvlan, ok := link.(*netlink.IPVlan)
	if !ok || ipvlan.Mode != netlink.IPVLAN_MODE_L3S {
		return fmt.Errorf("refusing to delete %s device of type %s: expected IPvLAN L3S", deviceName, link.Type())
	}
	if err := netlink.LinkDel(link); err != nil {
		return fmt.Errorf("delete %s device: %w", deviceName, err)
	}
	return nil
}

func addDevice(master netlink.Link) error {
	attrs := netlink.NewLinkAttrs()
	attrs.Name = deviceName
	attrs.ParentIndex = master.Attrs().Index
	return netlink.LinkAdd(&netlink.IPVlan{LinkAttrs: attrs, Mode: netlink.IPVLAN_MODE_L3S})
}

// UpdateXNetDev 根据已校验的配置重建宿主机上的 xnet 接口和 snat 转发规则。
// 宿主机接口和 Pod 接口挂在同一个父接口上，但分处不同的网络命名空间。
func UpdateXNetDev(ctx context.Context, conf subnet.Config, nodeAddr *net.IPNet) (routesManaged bool, err error) {
	script, err := natBatch(conf)
	if err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	master, err := netlink.LinkByName(conf.MasterInterface)
	if err != nil {
		return false, fmt.Errorf("find master device %q: %w", conf.MasterInterface, err)
	}
	routesManaged = true
	if err := CleanHostGWRoutes(); err != nil {
		return routesManaged, fmt.Errorf("clean previous host-gw routes: %w", err)
	}
	if err := ip.EnableIP4Forward(); err != nil {
		return routesManaged, fmt.Errorf("enable IPv4 forwarding: %w", err)
	}
	if err := cleanDevice(); err != nil {
		return routesManaged, err
	}
	if err := addDevice(master); err != nil {
		return routesManaged, fmt.Errorf("create %s device: %w", deviceName, err)
	}
	// A failed NAT transaction leaves the previous table intact; only undo our new device.
	defer func() {
		if err != nil {
			err = errors.Join(err, cleanDevice())
		}
	}()
	link, err := netlink.LinkByName(deviceName)
	if err != nil {
		return routesManaged, fmt.Errorf("find new %s device: %w", deviceName, err)
	}
	if err := netlink.AddrAdd(link, &netlink.Addr{IPNet: nodeAddr}); err != nil {
		return routesManaged, fmt.Errorf("set %s address to %s: %w", deviceName, nodeAddr, err)
	}
	if err := netlink.LinkSetUp(link); err != nil {
		return routesManaged, fmt.Errorf("bring %s up: %w", deviceName, err)
	}
	// Let the bounded transaction report whether it committed before deciding what to clean.
	return routesManaged, applyNAT(context.WithoutCancel(ctx), "configure", script)
}

func Clean() error {
	return errors.Join(cleanDevice(), applyNAT(context.Background(), "clean", deleteNATBatch))
}

func GetDefaultGatewayInterface() (string, error) {
	routes, err := netlink.RouteList(nil, syscall.AF_INET)
	if err != nil {
		return "", err
	}

	for _, route := range routes {
		if route.Dst == nil || route.Dst.String() == "0.0.0.0/0" {
			if route.LinkIndex <= 0 {
				return "", errors.New("Found default route but could not determine interface")
			}
			intf, err := net.InterfaceByIndex(route.LinkIndex)
			if err != nil {
				return "", errors.New("Cannot get interface name")
			}

			return intf.Name, nil
		}
	}

	return "", errors.New("Unable to find default route")
}
