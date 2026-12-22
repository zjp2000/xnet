package subnet

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadConfRejectsLegacyJSON(t *testing.T) {
	if _, err := ReadConf("testdata/legacy-subnet.json"); err == nil || !strings.Contains(err.Error(), "masterInterface") {
		t.Fatalf("ReadConf error = %v, want masterInterface error", err)
	}
}

func TestReadConfChecksNetwork(t *testing.T) {
	for _, tt := range []struct {
		name, pod, node, service, master, want string
	}{
		{"missing pod", "", "172.24.1.0/24", "10.96.0.0/12", "eth0", "podCIDR"},
		{"missing node", "172.24.0.0/16", "", "10.96.0.0/12", "eth0", "nodeCIDR"},
		{"missing service", "172.24.0.0/16", "172.24.1.0/24", "", "eth0", "serviceCIDR"},
		{"missing master", "172.24.0.0/16", "172.24.1.0/24", "10.96.0.0/12", "", "masterInterface"},
		{"bad service", "172.24.0.0/16", "172.24.1.0/24", "bad", "eth0", "serviceCIDR"},
		{"IPv6 service", "172.24.0.0/16", "172.24.1.0/24", "fd00::/64", "eth0", "serviceCIDR"},
		{"outside pod", "172.24.0.0/16", "172.25.1.0/24", "10.96.0.0/12", "eth0", "outside podCIDR"},
		{"no pod addresses", "172.24.0.0/16", "172.24.1.0/31", "10.96.0.0/12", "eth0", "no addresses left"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			conf := Config{PodCIDR: tt.pod, NodeCIDR: tt.node, ServiceCIDR: tt.service, MasterInterface: tt.master}
			path := filepath.Join(t.TempDir(), "subnet.json")
			if err := WriteConf(path, conf); err != nil {
				t.Fatal(err)
			}
			if _, err := ReadConf(path); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("ReadConf error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestWriteConfPublishesAtomicJSON(t *testing.T) {
	conf := Config{
		PodCIDR:         "172.24.0.0/21",
		ServiceCIDR:     "172.23.0.0/24",
		NodeCIDR:        "172.24.7.0/24",
		MasterInterface: "eth0",
	}
	path := filepath.Join(t.TempDir(), "xnet", "subnet.json")
	if err := WriteConf(path, conf); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile("testdata/subnet.json")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, bytes.TrimSpace(want)) {
		t.Fatalf("subnet JSON = %s; want %s", got, want)
	}

	if read, err := ReadConf(path); err != nil || *read != conf {
		t.Fatalf("ReadConf = %+v, %v; want %+v", read, err, conf)
	}

	old, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	conf.NodeCIDR = "172.24.6.0/24"
	conf.PolicyDir = "/run/xnet/subnet.json.policy"
	if err := WriteConf(path, conf); err != nil {
		t.Fatal(err)
	}
	previous, err := io.ReadAll(old)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(previous, got) {
		t.Fatalf("open reader saw the replacement: %s", previous)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var replacement Config
	if err := json.Unmarshal(data, &replacement); err != nil {
		t.Fatal(err)
	}
	if read, err := ReadConf(path); err != nil || *read != conf || replacement != conf {
		t.Fatalf("new reader saw %+v, %v; want %+v", read, err, conf)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0600 {
		t.Fatalf("subnet file mode = %o, want 600", fi.Mode().Perm())
	}
}
