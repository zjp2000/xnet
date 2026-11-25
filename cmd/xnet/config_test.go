package main

import "testing"

func TestLoadLegacySubnetConf(t *testing.T) {
	got, err := loadXNetSubnet("../../internal/subnet/testdata/legacy-subnet.json")
	if err != nil {
		t.Fatal(err)
	}
	if got.PodCIDR != "172.24.0.0/21" || got.ServiceCIDR != "172.23.0.0/24" ||
		got.NodeCIDR != "172.24.7.0/24" || got.Master.Type != "ipvlan" ||
		got.Master.Master != "eth0" || got.Master.Mode != "l2" ||
		got.DefaultNeighMac != "00:11:11:22:22:33" {
		t.Fatalf("unexpected subnet configuration: %+v", got)
	}
}
