// Modified for XNet.

package datapath

import (
	"errors"
	"fmt"
	"net"
	"syscall"

	"github.com/containernetworking/plugins/pkg/ip"
	"github.com/coreos/go-iptables/iptables"
	"github.com/vishvananda/netlink"

	"github.com/zjp2000/xnet/internal/subnet"
)

const deviceName = "xnet"

func mapMacvlanMode(mode string) netlink.MacvlanMode {
	switch {
	case mode == "passthru":
		return netlink.MACVLAN_MODE_PASSTHRU
	case mode == "private":
		return netlink.MACVLAN_MODE_PRIVATE
	case mode == "vepa":
		return netlink.MACVLAN_MODE_VEPA
	}
	return netlink.MACVLAN_MODE_BRIDGE // bridge
}

func mapIPVlanMode(mode string) netlink.IPVlanMode {
	switch {
	case mode == "l3":
		return netlink.IPVLAN_MODE_L3
	case mode == "l3s":
		return netlink.IPVLAN_MODE_L3S
	}
	return netlink.IPVLAN_MODE_L2 // l2
}

func cleanDevice() error {
	link, err := netlink.LinkByName(deviceName)
	var notFound netlink.LinkNotFoundError
	if errors.As(err, &notFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("find %s device: %w", deviceName, err)
	}
	switch link.Type() {
	case "ipvlan":
		if err := cleanTC(link); err != nil {
			return err
		}
	case "macvlan":
	default:
		return fmt.Errorf("refusing to delete %s device of type %s", deviceName, link.Type())
	}
	if err := netlink.LinkDel(link); err != nil {
		return fmt.Errorf("delete %s device: %w", deviceName, err)
	}
	return nil
}

func addDevice(master netlink.Link, conf subnet.Config) error {
	attrs := netlink.NewLinkAttrs()
	attrs.Name = deviceName
	attrs.ParentIndex = master.Attrs().Index
	if conf.Master.Type == "macvlan" {
		link := &netlink.Macvlan{LinkAttrs: attrs, Mode: mapMacvlanMode(conf.Master.Mode)}
		if err := netlink.LinkAdd(link); err != nil {
			return err
		}
		return netlink.SetPromiscOn(link)
	}
	return netlink.LinkAdd(&netlink.IPVlan{LinkAttrs: attrs, Mode: mapIPVlanMode(conf.Master.Mode)})
}

// UpdateXNetDev 根据已校验的配置重建宿主机上的 xnet 接口和转发规则。
// 宿主机接口和 Pod 接口挂在同一个父接口上，但分处不同的网络命名空间。
func UpdateXNetDev(conf subnet.Config, nodeAddr, serviceNet *net.IPNet) (err error) {
	if conf.Master.Type != "macvlan" && conf.Master.Type != "ipvlan" {
		return fmt.Errorf("unsupported device type %q", conf.Master.Type)
	}
	master, err := netlink.LinkByName(conf.Master.Master)
	if err != nil {
		return fmt.Errorf("find master device %q: %w", conf.Master.Master, err)
	}
	ipt, err := iptables.New()
	if err != nil {
		return fmt.Errorf("open iptables: %w", err)
	}
	if err := ip.EnableIP4Forward(); err != nil {
		return fmt.Errorf("enable IPv4 forwarding: %w", err)
	}
	if err := cleanDevice(); err != nil {
		return err
	}
	// 后续步骤失败时，清理残留接口和规则，但不恢复旧配置。
	defer func() {
		if err != nil {
			err = errors.Join(err, Clean())
		}
	}()

	if err := addDevice(master, conf); err != nil {
		return fmt.Errorf("create %s device: %w", deviceName, err)
	}
	link, err := netlink.LinkByName(deviceName)
	if err != nil {
		return fmt.Errorf("find new %s device: %w", deviceName, err)
	}
	if err := netlink.AddrAdd(link, &netlink.Addr{IPNet: nodeAddr}); err != nil {
		return fmt.Errorf("set %s address to %s: %w", deviceName, nodeAddr, err)
	}
	if err := netlink.LinkSetUp(link); err != nil {
		return fmt.Errorf("bring %s up: %w", deviceName, err)
	}
	if conf.Master.Type == "ipvlan" {
		if err := updateTC(master, link, serviceNet, conf.IPvlanL2()); err != nil {
			return fmt.Errorf("configure ipvlan tc: %w", err)
		}
	}
	if err := updateIptables(ipt, conf); err != nil {
		return fmt.Errorf("configure XNet iptables rules: %w", err)
	}
	return nil
}

func Clean() error {
	return errors.Join(cleanDevice(), cleanIptables())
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
