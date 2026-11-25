// Adapted from Glue for XNet (see README.md).

package main

import (
	"encoding/json"
	"fmt"
	"io/ioutil"
	"os"

	"github.com/containernetworking/cni/pkg/types"

	"github.com/zjp2000/xnet/internal/subnet"
)

/*
NetConf 文件格式
{
	"cniVersion": "1.0.0",
	"name": "xnet-net",
	"type": "xnet"
}
*/

const defaultDataDir = "/var/lib/cni/xnet"

type NetConf struct {
	types.NetConf

	IPAM       map[string]interface{} `json:"ipam,omitempty"`
	Delegate   map[string]interface{} `json:"delegate"`
	SubnetFile string                 `json:"subnetFile"`
	DataDir    string                 `json:"dataDir"`
}

// 加载cni配置
func loadNetConf(bytes []byte) (*NetConf, error) {
	n := &NetConf{
		SubnetFile: subnet.DefaultFile,
		DataDir:    defaultDataDir,
	}
	if err := json.Unmarshal(bytes, n); err != nil {
		return nil, fmt.Errorf("failed to load netconf: %v", err)
	}

	if n.Delegate == nil {
		n.Delegate = make(map[string]interface{})
	}

	n.Delegate["cniVersion"] = n.CNIVersion
	return n, nil
}

func loadXNetSubnet(path string) (*subnet.Config, error) {
	netConfBytes, err := ioutil.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			// Per spec should ignore error if resources are missing / already removed
			return nil, err
		}
		return nil, err
	}

	conf := &subnet.Config{}
	if err = json.Unmarshal(netConfBytes, conf); err != nil {
		return nil, fmt.Errorf("failed to parse netconf: %v", err)
	}

	if conf.PodCIDR == "" || conf.NodeCIDR == "" {
		return nil, fmt.Errorf("invalid xnet subnet file, no PodCIDR/NodeCIDR found")
	}
	if conf.Master.Type == "" {
		return nil, fmt.Errorf("invalid xnet subnet file, no 'type' field found")
	}
	if conf.Master.Master == "" {
		return nil, fmt.Errorf("invalid xnet subnet file, no 'master' field found")
	}
	if conf.DefaultNeighMac == "" {
		conf.DefaultNeighMac = "08:60:83:00:00:00"
	}

	return conf, nil
}
