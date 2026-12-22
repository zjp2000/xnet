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
		{"bad node", "10.0.0.0/16", "bad", "nodeCIDR must be an IPv4 CIDR"},
		{"IPv6 node", "10.0.0.0/16", "2001:db8::/64", "nodeCIDR must be an IPv4 CIDR"},
		{"IPv6 pod", "2001:db8::/64", "10.0.1.0/24", "podCIDR must be an IPv4 CIDR"},
		{"outside pod", "10.0.0.0/16", "10.1.0.0/24", "outside podCIDR"},
		{"node larger than pod", "10.0.0.0/24", "10.0.0.0/16", "outside podCIDR"},
		{"no pod addresses /31", "172.24.0.0/16", "172.24.1.0/31", "no addresses left"},
		{"no pod addresses /32", "172.24.0.0/16", "172.24.1.1/32", "no addresses left"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			conf := Config{PodCIDR: tt.pod, NodeCIDR: tt.node}
			_, _, _, err := NetworkInfo(&conf)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("NetworkInfo error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestNetworkInfo(t *testing.T) {
	for _, tt := range []struct{ cidr, addr, start, end string }{
		{"172.24.0.0/24", "172.24.0.1/24", "172.24.0.2", "172.24.0.254"},
		{"172.24.1.0/24", "172.24.1.1/24", "172.24.1.2", "172.24.1.254"},
		{"172.24.255.0/24", "172.24.255.1/24", "172.24.255.2", "172.24.255.254"},
		{"172.24.0.0/16", "172.24.0.1/16", "172.24.0.2", "172.24.255.254"},
		{"172.24.1.0/30", "172.24.1.1/30", "172.24.1.2", "172.24.1.2"},
	} {
		t.Run(tt.cidr, func(t *testing.T) {
			conf := Config{PodCIDR: "172.24.0.0/16", NodeCIDR: tt.cidr}
			start, end, addr, err := NetworkInfo(&conf)
			if err != nil || start.String() != tt.start || end.String() != tt.end || addr.String() != tt.addr {
				t.Fatalf("range=%s-%s xnet=%s err=%v", start, end, addr, err)
			}
		})
	}
}
