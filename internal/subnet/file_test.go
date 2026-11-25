package subnet

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestWriteConfPreservesLegacyJSON(t *testing.T) {
	conf := Config{
		PodCIDR:         "172.24.0.0/21",
		ServiceCIDR:     "172.23.0.0/24",
		NodeCIDR:        "172.24.7.0/24",
		DefaultNeighMac: "00:11:11:22:22:33",
	}
	conf.Master.Type, conf.Master.Master, conf.Master.Mode = "ipvlan", "eth0", "l2"
	path := filepath.Join(t.TempDir(), "xnet", "subnet.json")
	if err := WriteConf(path, conf); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile("testdata/legacy-subnet.json")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, bytes.TrimSpace(want)) {
		t.Fatalf("subnet JSON = %s; want %s", got, want)
	}
}
