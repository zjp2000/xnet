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

	// 生成IPAM参数
	ipam := map[string]interface{}{}
	ipam["type"] = "host-local"

	// 设置本节点负责的地址段
	var rangesSlice [][]map[string]interface{}
	if conf.Master.Type == "macvlan" {
		rangesSlice = append(rangesSlice, []map[string]interface{}{
			{
				"subnet":     conf.PodCIDR,
				"rangeStart": start.String(),
				"rangeEnd":   end.String(),
				"gateway":    nodeAddr.IP.String(), // macvlan使用节点ip作为网关
			},
		})
	} else {
		rangesSlice = append(rangesSlice, []map[string]interface{}{
			{
				"subnet":     conf.PodCIDR,
				"rangeStart": start.String(),
				"rangeEnd":   end.String(),
				"gateway":    ipvlanGW.String(), // ipvlan用最后一个有效地址作为网关
			},
		})
	}

	ipam["ranges"] = rangesSlice

	rtes := []types.Route{}

	// 默认路由不指定网关地址，使用CNI配置文件中的网关
	rtes = append(rtes, types.Route{Dst: net.IPNet{IP: net.IPv4zero, Mask: net.CIDRMask(0, 32)}})

	// 仅ipvlan场景需要增加服务网关
	if conf.Master.Type == "ipvlan" {
		svcNet, err := subnet.ParseIPv4CIDR("serviceCIDR", conf.ServiceCIDR)
		if err != nil {
			return nil, err
		}
		rtes = append(rtes, types.Route{Dst: *svcNet, GW: ipvlanSvcGW})
	}

	ipam["routes"] = rtes
	n.Delegate["ipam"] = ipam

	// 计算neighs
	nei := make(map[string]string)
	if conf.Master.Type == "ipvlan" {
		mac := conf.DefaultNeighMac
		if mac == "" {
			mac = "08:60:83:00:00:00"
		}
		nei[ipvlanSvcGW.String()] = mac
	}

	return nei, nil
}
