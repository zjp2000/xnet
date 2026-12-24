package main

import (
	"encoding/json"
	"fmt"

	"github.com/containernetworking/cni/pkg/types"

	"github.com/zjp2000/xnet/internal/subnet"
)

const defaultDataDir = "/var/lib/cni/xnet"

type NetConf struct {
	types.NetConf

	Delegate   map[string]interface{} `json:"delegate"`
	SubnetFile string                 `json:"subnetFile"`
	DataDir    string                 `json:"dataDir"`
}

func loadNetConf(data []byte) (*NetConf, error) {
	n := &NetConf{SubnetFile: subnet.DefaultFile, DataDir: defaultDataDir}
	if err := json.Unmarshal(data, n); err != nil {
		return nil, fmt.Errorf("parse CNI configuration: %w", err)
	}
	if n.Delegate == nil {
		n.Delegate = make(map[string]interface{})
	}
	return n, nil
}
