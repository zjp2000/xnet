// Modified for XNet.

package subnet

import "fmt"

const (
	DefaultFile = "/run/xnet/subnet.json"

	// IPvlanDefaultGatewayMAC ties the Pod's static neighbor to the node's tc redirect.
	IPvlanDefaultGatewayMAC = "02:00:00:00:00:fe"
)

// Config is the JSON contract between xnetd and the CNI plugin.
// Keep the historical key casing for compatibility with existing installations.
type Config struct {
	PodCIDR     string `json:"podCIDR"`
	ServiceCIDR string `json:"serviceCIDR"`
	NodeCIDR    string `json:"nodeCIDR"`
	Master      struct {
		// ipvlan macvlan
		Type string `json:"Type" yaml:"type"`
		// 通常是主机的 eth0 网卡
		Master string `json:"Master" yaml:"master"`
		// l2 l3s
		Mode string `json:"Mode" yaml:"mode"`
	} `json:"Master"`
	// 用于 ipvlan l2 的默认网关的静态 arp 表
	DefaultNeighMac string `json:"DefaultNeighMac" yaml:"defaultNeighMac,omitempty"`
	// PolicyDir 默认值是 /run/xnet/.policy
	PolicyDir string `json:"policyDir,omitempty"`
}

func (c Config) ValidateMode() error {
	mode := c.Master.Mode
	if c.PolicyDir != "" && (c.Master.Type != "ipvlan" || mode != "l3s") {
		return fmt.Errorf("NetworkPolicy requires ipvlan l3s")
	}
	switch c.Master.Type {
	case "macvlan":
		if mode != "bridge" {
			return fmt.Errorf("macvlan mode %q not supported, only support bridge", mode)
		}
	case "ipvlan":
		if mode != "l2" && mode != "l3s" {
			return fmt.Errorf("ipvlan mode %q not supported, only support l2 or l3s", mode)
		}
	default:
		return fmt.Errorf("CNI type %q not supported, only support macvlan or ipvlan", c.Master.Type)
	}
	return nil
}

func (c Config) IPvlanL2() bool {
	return c.Master.Type == "ipvlan" && (c.Master.Mode == "" || c.Master.Mode == "l2")
}

func (c Config) IPvlanL3() bool {
	return c.Master.Type == "ipvlan" && (c.Master.Mode == "l3" || c.Master.Mode == "l3s")
}
