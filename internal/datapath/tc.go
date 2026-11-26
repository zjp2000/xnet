// Modified for XNet.

package datapath

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"

	"github.com/zjp2000/xnet/internal/subnet"
)

const (
	tcServicePriority = 40000
	tcDefaultPriority = 40001
	tcEgress          = uint32(netlink.HANDLE_CLSACT&0xffff0000 | netlink.HANDLE_MIN_EGRESS&0x0000ffff)
)

func hasClsact(link netlink.Link) (bool, error) {
	qdiscs, err := netlink.QdiscList(link)
	if err != nil {
		return false, fmt.Errorf("list qdiscs for %s: %w", link.Attrs().Name, err)
	}
	for _, q := range qdiscs {
		if q.Type() == "clsact" {
			return true, nil
		}
	}
	return false, nil
}

// updateTC 将父接口上的虚拟网关流量导入宿主机 xnet 接口。
func updateTC(master, link netlink.Link, serviceNet *net.IPNet, ipvlanL2 bool) error {
	hasQdisc, err := hasClsact(master)
	if err != nil {
		return err
	}
	if !hasQdisc {
		qdisc := &netlink.GenericQdisc{
			QdiscAttrs: netlink.QdiscAttrs{
				LinkIndex: master.Attrs().Index,
				Parent:    netlink.HANDLE_CLSACT,
				Handle:    netlink.HANDLE_CLSACT & 0xffff0000,
			},
			QdiscType: "clsact",
		}
		if err := netlink.QdiscAdd(qdisc); err != nil {
			return fmt.Errorf("add clsact to %s: %w", master.Attrs().Name, err)
		}
	}

	redirect := netlink.NewMirredAction(link.Attrs().Index)
	redirect.MirredAction = netlink.TCA_INGRESS_REDIR

	// Service 流量：按 IPv4 目的地址匹配 Service CIDR，导入 xnet 入口交给 kube-proxy。
	filter := &netlink.U32{
		FilterAttrs: netlink.FilterAttrs{
			LinkIndex: master.Attrs().Index,
			Parent:    tcEgress,
			Priority:  tcServicePriority,
			Protocol:  unix.ETH_P_IP,
		},
		Sel: &netlink.TcU32Sel{
			Nkeys: 1,
			Flags: nl.TC_U32_TERMINAL,
			Keys: []netlink.TcU32Key{{
				Mask: binary.BigEndian.Uint32(serviceNet.Mask),
				Val:  binary.BigEndian.Uint32(serviceNet.IP.To4()),
				Off:  16, // IPv4 目的地址在报头中的字节偏移为 16。
			}},
		},
		Actions: []netlink.Action{redirect},
	}
	if err := netlink.FilterAdd(filter); err != nil {
		return fmt.Errorf("redirect Service traffic: %w", err)
	}

	// 默认网关流量（仅 ipvlan L2）：按虚拟网关的目的 MAC 匹配，避免宿主机转发后再次被截获。
	if !ipvlanL2 {
		return nil
	}
	mac, _ := net.ParseMAC(subnet.IPvlanDefaultGatewayMAC)
	attrs := filter.FilterAttrs
	attrs.Priority = tcDefaultPriority
	if err := netlink.FilterAdd(&netlink.Flower{
		FilterAttrs: attrs,
		DestMac:     mac,
		Actions:     []netlink.Action{redirect},
	}); err != nil {
		return fmt.Errorf("redirect default gateway traffic: %w", err)
	}
	return nil
}

func cleanTC(link netlink.Link) error {
	master, err := netlink.LinkByIndex(link.Attrs().ParentIndex)
	var notFound netlink.LinkNotFoundError
	if errors.As(err, &notFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("find parent of %s: %w", link.Attrs().Name, err)
	}
	hasQdisc, err := hasClsact(master)
	if err != nil || !hasQdisc {
		return err
	}
	filters, err := netlink.FilterList(master, tcEgress)
	if err != nil {
		return fmt.Errorf("list egress filters for %s: %w", master.Attrs().Name, err)
	}
	// 父接口的 clsact 可能被其他组件共用，只删除匹配 XNet 的过滤器。
	for _, filter := range filters {
		if redirectsToXNet(filter, link.Attrs().Index) {
			if err := netlink.FilterDel(filter); err != nil {
				return fmt.Errorf("remove XNet egress filter from %s: %w", master.Attrs().Name, err)
			}
		}
	}
	return nil
}

func redirectsToXNet(filter netlink.Filter, index int) bool {
	attrs := filter.Attrs()
	if attrs.Protocol != unix.ETH_P_IP {
		return false
	}
	var actions []netlink.Action
	switch f := filter.(type) {
	case *netlink.U32:
		if attrs.Priority != tcServicePriority {
			return false
		}
		actions = f.Actions
	case *netlink.Flower:
		if attrs.Priority != tcDefaultPriority || f.DestMac.String() != subnet.IPvlanDefaultGatewayMAC {
			return false
		}
		actions = f.Actions
	}
	if len(actions) != 1 {
		return false
	}
	action, ok := actions[0].(*netlink.MirredAction)
	return ok && action.MirredAction == netlink.TCA_INGRESS_REDIR && action.Ifindex == index
}
