// Adapted from Glue for XNet (see README.md).

package main

import (
	"errors"
	"fmt"
	"net"
	"syscall"

	"github.com/vishvananda/netlink"

	"github.com/zjp2000/xnet/internal/subnet"
)

const DefaltXNetDeviceName = "xnet"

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

func CleanDevices() error {
	link, err := netlink.LinkByName(DefaltXNetDeviceName)
	if err != nil {
		fmt.Printf("CleanDevices: no xnet device found, ignore\n")
		return nil
	}

	fmt.Printf("CleanDevices: delete xnet device...\n")
	return netlink.LinkDel(link)
}

func AddDevice(conf subnet.Config) error {
	link, err := netlink.LinkByName(conf.Master.Master)
	if err != nil {
		return err
	}

	la := netlink.NewLinkAttrs()
	la.Name = DefaltXNetDeviceName
	la.ParentIndex = link.Attrs().Index

	if conf.Master.Type == "macvlan" {
		fmt.Printf("AddDevice: start add macvlan device...\n")
		link := &netlink.Macvlan{
			LinkAttrs: la,
			Mode:      mapMacvlanMode(conf.Master.Mode),
		}

		if err := netlink.LinkAdd(link); err != nil {
			return err
		}

		// 设置父接口为混杂模式
		netlink.SetPromiscOn(link)
		fmt.Printf("AddDevice: add macvlan device success\n")
		return nil
	}

	if conf.Master.Type == "ipvlan" {
		fmt.Printf("AddDevice: start add ipvlan device...\n")
		link := &netlink.IPVlan{
			LinkAttrs: la,
			Mode:      mapIPVlanMode(conf.Master.Mode),
			//Flag: netlink.IPVLAN_FLAG_VEPA, // 此功能依赖外部交换机支持haripin模式
		}

		if err := netlink.LinkAdd(link); err != nil {
			return err
		}

		fmt.Printf("AddDevice: add ipvlan device success\n")
		return nil
	}

	return fmt.Errorf("Unsupported device type")
}

func UpdateXNetDev(conf subnet.Config) error {
	fmt.Printf("Update XNet Device..\n")
	if err := CleanDevices(); err != nil {
		return fmt.Errorf("ERROR: CleanDevices old config fail - %v\n", err)
	}

	err := AddDevice(conf)
	if err != nil {
		fmt.Printf("AddDevice: Add xnet device failed, err = %v\n", err)
		return fmt.Errorf("ERROR: Add xnet device fail, err=%+v\n", err)
	}

	xnetDev, err := netlink.LinkByName(DefaltXNetDeviceName)
	if err != nil {
		fmt.Printf("AddDevice: Cannot get xnet device err = %v\n", err)
		return err
	}

	_, _, nodeIP, _, _, err := subnet.NetworkInfo(&conf)
	if err != nil {
		return err
	}

	// 配置本机地址，直接使用pod掩码
	_, myip, _ := net.ParseCIDR(conf.PodCIDR)
	myip.IP = nodeIP

	fmt.Printf("Set XNet Device addr as %s\n", myip.String())

	addr, _ := netlink.ParseAddr(myip.String())
	err = netlink.AddrAdd(xnetDev, addr)
	if err != nil {
		fmt.Printf("AddDevice: Add addr failed, err = %v\n", err)
	}

	// 使能设备
	netlink.LinkSetUp(xnetDev)

	// 更新iptables配置
	UpdateIptables(conf)

	// 更新ipvlan配置
	if conf.Master.Type == "ipvlan" {
		err = UpdateIpvlanTcConfig(conf)
		if err != nil {
			fmt.Printf("update ipvlan paras failed\n")
			return fmt.Errorf("update ipvlan paras failed\n")
		}
	}

	return nil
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
