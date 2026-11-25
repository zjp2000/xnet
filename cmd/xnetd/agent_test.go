package main

import (
	"bytes"
	"io/ioutil"
	"path/filepath"
	"testing"

	"github.com/zjp2000/xnet/internal/subnet"
)

func TestWriteSubnetConfPreservesLegacyJSON(t *testing.T) {
	conf := subnet.Config{
		PodCIDR:         "172.24.0.0/21",
		ServiceCIDR:     "172.23.0.0/24",
		NodeCIDR:        "172.24.7.0/24",
		DefaultNeighMac: "00:11:11:22:22:33",
	}
	conf.Master.Type, conf.Master.Master, conf.Master.Mode = "ipvlan", "eth0", "l2"
	path := filepath.Join(t.TempDir(), "xnet", "subnet.json")
	if err := writeSubnetConf(path, conf); err != nil {
		t.Fatal(err)
	}
	got, err := ioutil.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want, err := ioutil.ReadFile("../../internal/subnet/testdata/legacy-subnet.json")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, bytes.TrimSpace(want)) {
		t.Fatalf("subnet JSON = %s; want %s", got, want)
	}
}
