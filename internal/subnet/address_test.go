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

func TestNetworkInfoL3(t *testing.T) {
	for _, tt := range []struct{ cidr, addr, start, end string }{
		{"172.24.0.0/24", "172.24.0.1/24", "172.24.0.2", "172.24.0.254"},
		{"172.24.1.0/24", "172.24.1.1/24", "172.24.1.2", "172.24.1.254"},
		{"172.24.7.0/24", "172.24.7.1/24", "172.24.7.2", "172.24.7.254"},
		{"172.24.0.0/21", "172.24.0.1/21", "172.24.0.2", "172.24.7.254"},
		{"172.24.0.4/30", "172.24.0.5/30", "172.24.0.6", "172.24.0.6"},
		{"172.24.0.0/31", "", "", ""},
	} {
		t.Run(tt.cidr, func(t *testing.T) {
			conf := Config{PodCIDR: "172.24.0.0/21", NodeCIDR: tt.cidr}
			conf.Master.Type, conf.Master.Mode = "ipvlan", "l3s"
			start, end, addr, gw, svcGW, err := NetworkInfo(&conf)
			if tt.addr == "" {
				if err == nil {
					t.Fatal("expected address exhaustion")
				}
				return
			}
			if err != nil || start.String() != tt.start || end.String() != tt.end || addr.String() != tt.addr || gw != nil || svcGW != nil {
				t.Fatalf("range=%s-%s xnet=%s gateways=%v/%v err=%v", start, end, addr, gw, svcGW, err)
			}
		})
	}
}
