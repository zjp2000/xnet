// Modified for XNet.

package main

import (
	"net"

	"github.com/containernetworking/cni/pkg/types"

	"github.com/zjp2000/xnet/internal/subnet"
)

func genDelegateInfo(n *NetConf, conf *subnet.Config) (map[string]string, error) {
	n.Delegate["name"] = n.Name
	n.Delegate["type"] = conf.Master.Type
	n.Delegate["master"] = conf.Master.Master
	n.Delegate["cniVersion"] = n.CNIVersion

	if conf.Master.Mode != "" {
		n.Delegate["mode"] = conf.Master.Mode
	}

	start, end, nodeAddr, ipvlanGW, ipvlanSvcGW, err := subnet.NetworkInfo(conf)
	if err != nil {
		return nil, err
	}

	ipam := map[string]interface{}{}
	ipam["type"] = "host-local"

	if conf.IPvlanL3() {
		// host-local 必须返回一个 gateway，但 L3 路由不使用它；ADD 完成后由 XNet 配置直连默认路由。
		ipam["ranges"] = [][]map[string]interface{}{{{
			"subnet": conf.NodeCIDR, "rangeStart": start.String(), "rangeEnd": end.String(), "gateway": nodeAddr.IP.String(),
		}}}
		n.Delegate["ipam"] = ipam
		return nil, nil
	}

	// Pod 使用集群 PodCIDR 的掩码，但 host-local 只从本节点的地址范围中分配。
	var rangesSlice [][]map[string]interface{}
	if conf.Master.Type == "macvlan" {
		rangesSlice = append(rangesSlice, []map[string]interface{}{
			{
				"subnet":     conf.PodCIDR,
				"rangeStart": start.String(),
				"rangeEnd":   end.String(),
				"gateway":    nodeAddr.IP.String(), // macvlan 以宿主机 xnet 接口地址为网关。
			},
		})
	} else {
		rangesSlice = append(rangesSlice, []map[string]interface{}{
			{
				"subnet":     conf.PodCIDR,
				"rangeStart": start.String(),
				"rangeEnd":   end.String(),
				"gateway":    ipvlanGW.String(), // ipvlan 以 PodCIDR 预留的末尾可用地址为网关。
			},
		})
	}

	ipam["ranges"] = rangesSlice

	rtes := []types.Route{}

	// 默认路由不显式填写下一跳，由委托插件使用 host-local 返回的网关。
	rtes = append(rtes, types.Route{Dst: net.IPNet{IP: net.IPv4zero, Mask: net.CIDRMask(0, 32)}})

	// ipvlan 为 Service CIDR 指定单独的下一跳，不走上面的默认网关。
	if conf.Master.Type == "ipvlan" {
		svcNet, err := subnet.ParseIPv4CIDR("serviceCIDR", conf.ServiceCIDR)
		if err != nil {
			return nil, err
		}
		rtes = append(rtes, types.Route{Dst: *svcNet, GW: ipvlanSvcGW})
	}

	ipam["routes"] = rtes
	n.Delegate["ipam"] = ipam

	// 虚拟下一跳不响应 ARP，用静态邻居让 Pod 发出可被宿主机接管的帧。
	nei := make(map[string]string)
	if conf.Master.Type == "ipvlan" {
		mac := conf.DefaultNeighMac
		if mac == "" {
			mac = "08:60:83:00:00:00"
		}
		nei[ipvlanSvcGW.String()] = mac
		if conf.IPvlanL2() {
			nei[ipvlanGW.String()] = subnet.IPvlanDefaultGatewayMAC
		}
	}

	return nei, nil
}
