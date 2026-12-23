package agent

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateAndDefault(t *testing.T) {
	for _, tt := range []struct {
		name, pod, service, node string
		policy                   bool
		wantErr                  string
	}{
		{"kubernetes", "", "", "", false, ""},
		{"kubernetes policy", "", "", "", true, ""},
		{"standalone", "172.24.0.0/16", "10.96.0.0/12", "172.24.1.0/24", false, ""},
		{"standalone policy", "172.24.0.0/16", "10.96.0.0/12", "172.24.1.0/24", true, "NetworkPolicy requires Kubernetes"},
		{"pod only", "172.24.0.0/16", "", "", false, "must be supplied together"},
		{"service only", "", "10.96.0.0/12", "", false, "must be supplied together"},
		{"node only", "", "", "172.24.1.0/24", false, "must be supplied together"},
		{"pod and node", "172.24.0.0/16", "", "172.24.1.0/24", false, "must be supplied together"},
		{"pod and service", "172.24.0.0/16", "10.96.0.0/12", "", false, "must be supplied together"},
		{"service and node", "", "10.96.0.0/12", "172.24.1.0/24", false, "must be supplied together"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			subnetFile := filepath.Join(t.TempDir(), "subnet.json")
			opts := Options{PodCIDR: tt.pod, ServiceCIDR: tt.service, NodeCIDR: tt.node, MasterInterface: "eth0", SubnetFile: subnetFile, NetworkPolicy: tt.policy}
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
				wantDir = subnetFile + ".policy"
			}
			if opts.MasterInterface != "eth0" || opts.Config().PolicyDir != wantDir {
				t.Fatalf("unexpected config: %+v", opts.Config())
			}
		})
	}
}

func TestValidateRejectsInvalidStandaloneCIDRs(t *testing.T) {
	for _, cidr := range []string{"bad", "::/64"} {
		opts := Options{PodCIDR: cidr, ServiceCIDR: "10.96.0.0/12", NodeCIDR: "172.24.1.0/24", MasterInterface: "eth0"}
		if err := opts.ValidateAndDefault(); err == nil {
			t.Fatalf("accepted pod CIDR %q", cidr)
		}
	}
}
