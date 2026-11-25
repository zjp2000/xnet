// Adapted from Glue for XNet (see README.md).

package subnet

const DefaultFile = "/run/xnet/subnet.json"

// Config is the JSON contract between xnetd and the CNI plugin.
// Keep the historical key casing for compatibility with existing installations.
type Config struct {
	PodCIDR     string `json:"podCIDR"`
	ServiceCIDR string `json:"serviceCIDR"`
	NodeCIDR    string `json:"nodeCIDR"`
	Master      struct {
		Type   string `json:"Type" yaml:"type"`
		Master string `json:"Master" yaml:"master"`
		Mode   string `json:"Mode" yaml:"mode"`
	} `json:"Master"`
	DefaultNeighMac string `json:"DefaultNeighMac" yaml:"defaultNeighMac,omitempty"`
}
