package agent

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/zjp2000/xnet/internal/subnet"
)

func TestValidateAndDefault(t *testing.T) {
	for _, tt := range []struct {
		name, pod, node, service string
		policy                   bool
		wantErr                  string
	}{
		{"kubernetes", "", "", "", false, ""},
		{"kubernetes policy", "", "", "", true, ""},
		{"standalone", "172.24.0.0/16", "172.24.1.0/24", "10.96.0.0/12", false, ""},
		{"standalone policy", "172.24.0.0/16", "172.24.1.0/24", "10.96.0.0/12", true, "NetworkPolicy requires Kubernetes configuration"},
		{"missing node CIDR", "172.24.0.0/16", "", "10.96.0.0/12", false, "requires ServiceCIDR and NodeCIDR"},
		{"missing service CIDR", "172.24.0.0/16", "172.24.1.0/24", "", false, "requires ServiceCIDR and NodeCIDR"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			opts := Options{
				Config:            subnet.Config{PodCIDR: tt.pod, ServiceCIDR: tt.service, MasterInterface: "eth0", PolicyDir: "/ignored"},
				SubnetFile:        filepath.Join(t.TempDir(), "subnet.json"),
				RequestedNodeCIDR: tt.node, NetworkPolicy: tt.policy,
			}
			err := opts.ValidateAndDefault()
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("ValidateAndDefault() = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			wantDir := ""
			if tt.policy {
				wantDir = opts.SubnetFile + ".policy"
			}
			if opts.Config.MasterInterface != "eth0" || opts.Config.PolicyDir != wantDir {
				t.Fatalf("unexpected config: %+v", opts.Config)
			}
		})
	}
}
