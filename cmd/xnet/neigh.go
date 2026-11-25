// Adapted from Glue for XNet (see README.md).

package main

import (
	"fmt"
	"net"
	"syscall"

	"github.com/containernetworking/cni/pkg/skel"
	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/vishvananda/netlink"
)

// NeighList: [{LinkIndex:2 Family:2 State:2 Type:1 Flags:0 IP:172.24.0.212 HardwareAddr:08:00:27:7b:78:5b LLIPAddr:<nil> Vlan:0 VNI:0 MasterIndex:0}]
func updateNeigh(neighs map[string]string, args *skel.CmdArgs) error {
	netns, err := ns.GetNS(args.Netns)
	if err != nil {
		return fmt.Errorf("failed to open netns %q: %v", args.Netns, err)
	}
	defer netns.Close()

	ifName := "eth0"
	for k, v := range neighs {
		//fmt.Printf("Neigh key = %v, value = %v\n", k, v)

		ip := net.ParseIP(k)
		hw, err := net.ParseMAC(v)
		if err != nil || ip == nil {
			//fmt.Printf("Parse Neigh fail, key = %v, value = %v\n", k, v)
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
				//fmt.Printf("failed to add neigh key = %v, value = %v\n", k, v)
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
