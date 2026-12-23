package agent

import (
	"path/filepath"
	"testing"
)

func TestValidateAndDefault(t *testing.T) {
	for _, policy := range []bool{false, true} {
		opts := Options{MasterInterface: "eth0", SubnetFile: "subnet.json", NetworkPolicy: policy}
		if err := opts.ValidateAndDefault(); err != nil {
			t.Fatal(err)
		}
		wantDir := ""
		if policy {
			abs, err := filepath.Abs(opts.SubnetFile)
			if err != nil {
				t.Fatal(err)
			}
			wantDir = abs + ".policy"
		}
		if opts.Config().MasterInterface != "eth0" || opts.Config().PolicyDir != wantDir {
			t.Fatalf("unexpected config: %+v", opts.Config())
		}
	}
}
