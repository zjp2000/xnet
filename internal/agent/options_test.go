package agent

import (
	"path/filepath"
	"testing"

	"github.com/zjp2000/xnet/internal/subnet"
)

func TestValidateAndDefault(t *testing.T) {
	for _, tt := range []struct {
		name, pod, node, service string
		policy, valid            bool
	}{
		{"kubernetes", "", "", "", false, true},
		{"kubernetes policy", "", "", "", true, true},
		{"standalone", "172.24.0.0/16", "172.24.1.0/24", "10.96.0.0/12", false, true},
		{"standalone policy", "172.24.0.0/16", "172.24.1.0/24", "10.96.0.0/12", true, false},
		{"missing node CIDR", "172.24.0.0/16", "", "10.96.0.0/12", false, false},
		{"missing service CIDR", "172.24.0.0/16", "172.24.1.0/24", "", false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			opts := Options{
				Config:            subnet.Config{PodCIDR: tt.pod, ServiceCIDR: tt.service, MasterInterface: "eth0", PolicyDir: "/ignored"},
				SubnetFile:        filepath.Join(t.TempDir(), "subnet.json"),
				RequestedNodeCIDR: tt.node, NetworkPolicy: tt.policy,
			}
			if err := opts.ValidateAndDefault(); (err == nil) != tt.valid {
				t.Fatalf("ValidateAndDefault() = %v, want valid = %v", err, tt.valid)
			}
			if tt.valid {
				wantDir := ""
				if tt.policy {
					wantDir = opts.SubnetFile + ".policy"
				}
				if opts.Config.MasterInterface != "eth0" || opts.Config.PolicyDir != wantDir {
					t.Fatalf("unexpected config: %+v", opts.Config)
				}
			}
		})
	}
}
