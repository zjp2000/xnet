package main

import (
	"encoding/json"
	"testing"

	"github.com/containernetworking/plugins/plugins/ipam/host-local/backend/allocator"

	"github.com/zjp2000/xnet/internal/subnet"
)

func TestDelegateIPAM(t *testing.T) {
	for _, tt := range []struct {
		device, nodeCIDR, start, end, gateway string
	}{
		{"macvlan", "172.24.0.0/24", "172.24.0.2", "172.24.0.255", "172.24.0.1"},
		{"ipvlan", "172.24.7.0/24", "172.24.7.1", "172.24.7.252", "172.24.7.254"},
	} {
		t.Run(tt.device, func(t *testing.T) {
			conf, err := loadNetConf([]byte(`{"name":"xnet-net","type":"xnet","cniVersion":"1.0.0"}`))
			if err != nil {
				t.Fatal(err)
			}
			network := subnet.Config{
				PodCIDR: "172.24.0.0/21", NodeCIDR: tt.nodeCIDR, ServiceCIDR: "172.23.0.0/24",
			}
			network.Master.Type = tt.device
			network.Master.Master = "eth0"
			neighs, err := genDelegateInfo(conf, &network)
			if err != nil {
				t.Fatal(err)
			}
			if tt.device == "ipvlan" && neighs["172.24.7.253"] != "08:60:83:00:00:00" {
				t.Fatalf("unexpected ipvlan neighbours: %v", neighs)
			}
			data, err := json.Marshal(conf.Delegate)
			if err != nil {
				t.Fatal(err)
			}
			ipam, _, err := allocator.LoadIPAMConfig(data, "")
			if err != nil {
				t.Fatalf("host-local rejected delegate config: %v", err)
			}
			got := ipam.Ranges[0][0]
			if ipam.Type != "host-local" || got.RangeStart.String() != tt.start ||
				got.RangeEnd.String() != tt.end || got.Gateway.String() != tt.gateway {
				t.Fatalf("unexpected IPAM type or range: type=%s range=%+v", ipam.Type, got)
			}
		})
	}
}
