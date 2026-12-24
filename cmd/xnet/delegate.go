package main

import (
	"encoding/json"
	"fmt"

	"github.com/zjp2000/xnet/internal/subnet"
)

const ipvlanPlugin = "ipvlan"

type hostLocalIPAM struct {
	Type   string             `json:"type"`
	Ranges [][]hostLocalRange `json:"ranges"`
}

type hostLocalRange struct {
	Subnet     string `json:"subnet"`
	RangeStart string `json:"rangeStart"`
	RangeEnd   string `json:"rangeEnd"`
	Gateway    string `json:"gateway"`
}

func buildDelegateConfig(n *NetConf, conf *subnet.Config, policyDir, policyRecord string) ([]byte, error) {
	start, end, nodeAddr, err := subnet.NetworkInfo(conf)
	if err != nil {
		return nil, fmt.Errorf("calculate host-local range: %w", err)
	}

	delegate := make(map[string]interface{}, len(n.Delegate)+5)
	for key, value := range n.Delegate {
		delegate[key] = value
	}
	for _, key := range []string{"xnetPolicyDir", "xnetPolicyRecord", "prevResult"} {
		delete(delegate, key)
	}
	delegate["name"] = n.Name
	delegate["type"] = ipvlanPlugin
	delegate["mode"] = "l3s"
	delegate["master"] = conf.MasterInterface
	delegate["cniVersion"] = n.CNIVersion
	delegate["ipam"] = hostLocalIPAM{Type: "host-local", Ranges: [][]hostLocalRange{{{
		Subnet: conf.NodeCIDR, RangeStart: start.String(), RangeEnd: end.String(), Gateway: nodeAddr.IP.String(),
	}}}}
	if policyDir != "" && policyRecord != "" {
		delegate["xnetPolicyDir"] = policyDir
		delegate["xnetPolicyRecord"] = policyRecord
	}
	data, err := json.Marshal(delegate)
	if err != nil {
		return nil, fmt.Errorf("marshal delegate configuration: %w", err)
	}
	return data, nil
}
