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
		"delegate":{"type":"macvlan","mode":"bridge","master":"wrong","ipam":{"type":"other"},"mtu":1400,"xnetPolicyDir":"fake","xnetPolicyRecord":"fake","prevResult":{"bad":true}}}`))
	if err != nil {
		t.Fatal(err)
	}
	network := subnet.Config{
		PodCIDR: "172.24.0.0/21", NodeCIDR: "172.24.1.0/24", ServiceCIDR: "172.23.0.0/24", MasterInterface: "eth0",
	}
	data, err := buildDelegateConfig(conf, &network, "", "")
	if err != nil {
		t.Fatal(err)
	}
	var delegate map[string]interface{}
	if err := json.Unmarshal(data, &delegate); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]interface{}{
		"type": "ipvlan", "mode": "l3s", "master": "eth0", "name": "xnet-net", "cniVersion": "1.0.0", "mtu": float64(1400),
	} {
		if got := delegate[key]; got != want {
			t.Fatalf("delegate %s = %v, want %v", key, got, want)
		}
	}
	for _, key := range []string{"xnetPolicyDir", "xnetPolicyRecord", "prevResult"} {
		if _, ok := delegate[key]; ok {
			t.Fatalf("untrusted %s was retained", key)
		}
	}
	if conf.Delegate["type"] != "macvlan" || conf.Delegate["master"] != "wrong" {
		t.Fatalf("buildDelegateConfig mutated input: %#v", conf.Delegate)
	}
	policyData, err := buildDelegateConfig(conf, &network, "/trusted/policy", "trusted-record")
	if err != nil {
		t.Fatal(err)
	}
	var policyDelegate map[string]interface{}
	if err := json.Unmarshal(policyData, &policyDelegate); err != nil {
		t.Fatal(err)
	}
	if policyDelegate["xnetPolicyDir"] != "/trusted/policy" || policyDelegate["xnetPolicyRecord"] != "trusted-record" {
		t.Fatalf("trusted policy metadata missing: %#v", policyDelegate)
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
