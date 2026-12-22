// Modified for XNet.

package subnet

const DefaultFile = "/run/xnet/subnet.json"

// Config is the JSON contract between xnetd and the CNI plugin.
type Config struct {
	PodCIDR         string `json:"podCIDR"`
	ServiceCIDR     string `json:"serviceCIDR"`
	NodeCIDR        string `json:"nodeCIDR"`
	MasterInterface string `json:"masterInterface"`
	PolicyDir       string `json:"policyDir,omitempty"`
}
