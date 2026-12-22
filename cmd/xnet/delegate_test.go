package main

import (
	"encoding/json"
	"net"
	"testing"

	"github.com/containernetworking/plugins/plugins/ipam/host-local/backend/allocator"

	"github.com/zjp2000/xnet/internal/subnet"
)

func TestDelegateIPAM(t *testing.T) {
	conf, err := loadNetConf([]byte(`{"name":"xnet-net","type":"xnet","cniVersion":"1.0.0",
		"delegate":{"type":"macvlan","mode":"bridge","master":"wrong","ipam":{"type":"other"},"mtu":1400}}`))
	if err != nil {
		t.Fatal(err)
	}
	network := subnet.Config{
		PodCIDR: "172.24.0.0/21", NodeCIDR: "172.24.1.0/24", ServiceCIDR: "172.23.0.0/24", MasterInterface: "eth0",
	}
	if err := genDelegateInfo(conf, &network); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]interface{}{
		"type": "ipvlan", "mode": "l3s", "master": "eth0", "name": "xnet-net", "cniVersion": "1.0.0", "mtu": float64(1400),
	} {
		if got := conf.Delegate[key]; got != want {
			t.Fatalf("delegate %s = %v, want %v", key, got, want)
		}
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
	if ipam.Type != "host-local" || (*net.IPNet)(&got.Subnet).String() != network.NodeCIDR ||
		got.RangeStart.String() != "172.24.1.2" || got.RangeEnd.String() != "172.24.1.254" ||
		got.Gateway.String() != "172.24.1.1" || len(ipam.Routes) != 0 {
		t.Fatalf("unexpected IPAM type, range or routes: type=%s range=%+v routes=%v", ipam.Type, got, ipam.Routes)
	}
}
