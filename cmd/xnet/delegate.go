// Modified for XNet.

package main

import "github.com/zjp2000/xnet/internal/subnet"

func genDelegateInfo(n *NetConf, conf *subnet.Config) error {
	start, end, nodeAddr, err := subnet.NetworkInfo(conf)
	if err != nil {
		return err
	}
	n.Delegate["name"] = n.Name
	n.Delegate["type"] = "ipvlan"
	n.Delegate["mode"] = "l3s"
	n.Delegate["master"] = conf.MasterInterface
	n.Delegate["cniVersion"] = n.CNIVersion

	// host-local 必须返回 gateway，但 Pod 的直连默认路由不使用它。
	n.Delegate["ipam"] = map[string]interface{}{
		"type": "host-local",
		"ranges": [][]map[string]interface{}{{{
			"subnet": conf.NodeCIDR, "rangeStart": start.String(), "rangeEnd": end.String(), "gateway": nodeAddr.IP.String(),
		}}},
	}
	return nil
}
