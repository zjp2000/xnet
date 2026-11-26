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

func TestReadConfAcceptsLegacyJSON(t *testing.T) {
	got, err := ReadConf("testdata/legacy-subnet.json")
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

func TestReadConfChecksMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "subnet.json")
	for _, tt := range []struct {
		kind, mode, want string
	}{
		{"macvlan", "", "bridge"},
		{"ipvlan", "", "l2"},
		{"ipvlan", "l3", ""},
	} {
		t.Run(tt.kind+"/"+tt.mode, func(t *testing.T) {
			conf := Config{PodCIDR: "172.24.0.0/21", NodeCIDR: "172.24.7.0/24"}
			conf.Master.Type, conf.Master.Master, conf.Master.Mode = tt.kind, "eth0", tt.mode
			if err := WriteConf(path, conf); err != nil {
				t.Fatal(err)
			}
			got, err := ReadConf(path)
			if tt.want == "" {
				if err == nil || !strings.Contains(err.Error(), "mode") {
					t.Fatalf("ReadConf() error = %v, want mode error", err)
				}
			} else if err != nil || got.Master.Mode != tt.want {
				t.Fatalf("ReadConf() = %+v, %v; want mode %q", got, err, tt.want)
			}
		})
	}
}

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

	old, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	conf.NodeCIDR = "172.24.6.0/24"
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
	if replacement.NodeCIDR != conf.NodeCIDR {
		t.Fatalf("new reader saw nodeCIDR %s, want %s", replacement.NodeCIDR, conf.NodeCIDR)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0600 {
		t.Fatalf("subnet file mode = %o, want 600", fi.Mode().Perm())
	}
}
