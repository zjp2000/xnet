package subnet

import (
	"strings"
	"testing"
)

func TestNetworkInfoRejectsInvalidCIDRs(t *testing.T) {
	for _, tt := range []struct {
		name, pod, node, want string
	}{
		{"bad pod", "bad", "10.0.1.0/24", "podCIDR must be an IPv4 CIDR"},
		{"bad node", "10.0.0.0/16", "2001:db8::/64", "nodeCIDR must be an IPv4 CIDR"},
		{"outside pod", "10.0.0.0/16", "10.1.0.0/24", "outside podCIDR"},
		{"node larger than pod", "10.0.0.0/24", "10.0.0.0/16", "outside podCIDR"},
		{"no pod addresses", "10.0.0.0/24", "10.0.0.254/31", "no addresses left"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			conf := Config{PodCIDR: tt.pod, NodeCIDR: tt.node}
			conf.Master.Type = "ipvlan"
			_, _, _, _, _, err := NetworkInfo(&conf)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("NetworkInfo error = %v, want %q", err, tt.want)
			}
		})
	}
}
