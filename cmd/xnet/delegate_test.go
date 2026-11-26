package main

import (
	"encoding/json"
	"maps"
	"testing"

	"github.com/containernetworking/plugins/plugins/ipam/host-local/backend/allocator"

	"github.com/zjp2000/xnet/internal/subnet"
)

func TestDelegateIPAM(t *testing.T) {
	for _, tt := range []struct {
		device, mode, nodeCIDR, start, end, gateway string
		prefix, routes                              int
		neighbors                                   map[string]string
	}{
		{"macvlan", "bridge", "172.24.0.0/24", "172.24.0.2", "172.24.0.255", "172.24.0.1", 21, 1, nil},
		{"ipvlan", "l2", "172.24.7.0/24", "172.24.7.1", "172.24.7.252", "172.24.7.254", 21, 2,
			map[string]string{"172.24.7.253": "08:60:83:00:00:00", "172.24.7.254": subnet.IPvlanDefaultGatewayMAC}},
		{"ipvlan", "l3", "172.24.7.0/24", "172.24.7.2", "172.24.7.254", "172.24.7.1", 24, 0, nil},
		{"ipvlan", "l3s", "172.24.1.0/24", "172.24.1.2", "172.24.1.254", "172.24.1.1", 24, 0, nil},
	} {
		t.Run(tt.device+"/"+tt.mode, func(t *testing.T) {
			conf, err := loadNetConf([]byte(`{"name":"xnet-net","type":"xnet","cniVersion":"1.0.0"}`))
			if err != nil {
				t.Fatal(err)
			}
			network := subnet.Config{
				PodCIDR: "172.24.0.0/21", NodeCIDR: tt.nodeCIDR, ServiceCIDR: "172.23.0.0/24",
			}
			network.Master.Type = tt.device
			network.Master.Master = "eth0"
			network.Master.Mode = tt.mode
			neighs, err := genDelegateInfo(conf, &network)
			if err != nil {
				t.Fatal(err)
			}
			if !maps.Equal(neighs, tt.neighbors) {
				t.Fatalf("unexpected neighbors: got %v, want %v", neighs, tt.neighbors)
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
			prefix, _ := got.Subnet.Mask.Size()
			if ipam.Type != "host-local" || got.RangeStart.String() != tt.start ||
				got.RangeEnd.String() != tt.end || got.Gateway.String() != tt.gateway || prefix != tt.prefix || len(ipam.Routes) != tt.routes {
				t.Fatalf("unexpected IPAM type, range or routes: type=%s range=%+v routes=%v", ipam.Type, got, ipam.Routes)
			}
		})
	}
}
