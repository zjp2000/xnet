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
)

const (
	tcPriority = 40000
	tcEgress   = uint32(netlink.HANDLE_CLSACT&0xffff0000 | netlink.HANDLE_MIN_EGRESS&0x0000ffff)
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

// updateTC 将父接口出方向的 Service 流量重定向到宿主机 xnet 接口的入方向。
func updateTC(master, link netlink.Link, serviceNet *net.IPNet) error {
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
	filter := &netlink.U32{
		FilterAttrs: netlink.FilterAttrs{
			LinkIndex: master.Attrs().Index,
			Parent:    tcEgress,
			Priority:  tcPriority,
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
	return netlink.FilterAdd(filter)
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
	u32, ok := filter.(*netlink.U32)
	if !ok || u32.Priority != tcPriority || u32.Protocol != unix.ETH_P_IP || len(u32.Actions) != 1 {
		return false
	}
	action, ok := u32.Actions[0].(*netlink.MirredAction)
	return ok && action.MirredAction == netlink.TCA_INGRESS_REDIR && action.Ifindex == index
}
