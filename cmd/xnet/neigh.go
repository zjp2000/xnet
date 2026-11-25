// Modified for XNet.

package main

import (
	"fmt"
	"net"
	"syscall"

	"github.com/containernetworking/cni/pkg/skel"
	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/vishvananda/netlink"
)

// updateNeigh 在 Pod 的网络命名空间内查找接口并写入永久 IPv4 邻居项。
func updateNeigh(neighs map[string]string, args *skel.CmdArgs) error {
	netns, err := ns.GetNS(args.Netns)
	if err != nil {
		return fmt.Errorf("failed to open netns %q: %v", args.Netns, err)
	}
	defer netns.Close()

	// shortcut: 目前只处理 eth0；支持其他接口名时应使用运行时传入的 args.IfName。
	ifName := "eth0"
	for k, v := range neighs {
		ip := net.ParseIP(k)
		hw, err := net.ParseMAC(v)
		if err != nil || ip == nil {
			return fmt.Errorf("Parse neigh arg fail, key = %v, value = %v\n", k, v)
		}

		err = netns.Do(func(_ ns.NetNS) error {
			iflink, err := netlink.LinkByName(ifName)
			if err != nil {
				return fmt.Errorf("failed to get ipvlan device %q: %v", ifName, err)
			}

			neigh := &netlink.Neigh{
				LinkIndex:    iflink.Attrs().Index,
				Family:       syscall.AF_INET,
				State:        netlink.NUD_PERMANENT,
				IP:           ip,
				HardwareAddr: hw,
			}

			err = netlink.NeighAdd(neigh)
			if err != nil {
				return fmt.Errorf("failed to add neigh key = %v, value = %v\n", k, v)
			}
			return nil
		})

		if err != nil {
			return err
		}
	}
	return nil
}
