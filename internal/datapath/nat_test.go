package datapath

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zjp2000/xnet/internal/subnet"
)

func TestNATBatch(t *testing.T) {
	for _, tc := range []struct {
		pod, node, service, parent, podRange, nodeRange string
	}{
		{"172.24.0.0/21", "172.24.0.0/24", "172.23.0.0/24", "eth0", "172.24.0.0/21", "172.24.0.0/24"},
		{"10.244.0.7/16", "10.244.1.3/24", "10.96.0.0/12", "vlan-eth.10", "10.244.0.0/16", "10.244.1.0/24"},
	} {
		t.Run(tc.parent, func(t *testing.T) {
			batch, err := natBatch(subnet.Config{PodCIDR: tc.pod, NodeCIDR: tc.node, ServiceCIDR: tc.service, MasterInterface: tc.parent})
			if err != nil {
				t.Fatal(err)
			}
			const rule = "add rule ip xnet_nat postrouting "
			lines := strings.Split(strings.TrimSuffix(batch, "\n"), "\n")
			if len(lines) != 6 || strings.Join(lines[:3], "\n") != deleteNATBatch+"add table ip xnet_nat" ||
				lines[3] != "add chain ip xnet_nat postrouting { type nat hook postrouting priority 110; policy accept; }" {
				t.Fatalf("invalid NAT rebuild: %s", batch)
			}
			for i, want := range [][]string{
				{"ip daddr != " + tc.podRange, `oifname "` + tc.parent + `"`, "fib saddr type != local", "ct original ip daddr != " + tc.service},
				{"ip daddr " + tc.nodeRange, `oifname "` + deviceName + `"`, "ct original ip daddr " + tc.service},
			} {
				line := lines[4+i]
				if !strings.HasPrefix(line, rule+"ip saddr "+tc.nodeRange+" ") || !strings.HasSuffix(line, " counter masquerade") {
					t.Errorf("invalid NAT rule: %s", line)
				}
				for _, match := range want {
					if !strings.Contains(line, " "+match+" ") {
						t.Errorf("missing match %q in %s", match, line)
					}
				}
			}
			if strings.Contains(lines[5], "fib ") {
				t.Errorf("unexpected source FIB match on local Service rule: %s", lines[5])
			}
		})
	}
}

func TestNATBatchRejectsInvalidInput(t *testing.T) {
	for _, tc := range []struct{ field, value string }{
		{"podCIDR", "bad"}, {"nodeCIDR", "::/64"}, {"serviceCIDR", "10.96.0.1"},
		{"interface", ""}, {"interface", "."}, {"interface", "eth0\n"}, {"interface", `eth"0`},
		{"interface", `eth\0`}, {"interface", "eth*"}, {"interface", "1234567890123456"},
	} {
		t.Run(tc.field+"/"+tc.value, func(t *testing.T) {
			conf := subnet.Config{PodCIDR: "10.244.0.0/16", NodeCIDR: "10.244.1.0/24", ServiceCIDR: "10.96.0.0/12", MasterInterface: "eth0"}
			*map[string]*string{"podCIDR": &conf.PodCIDR, "nodeCIDR": &conf.NodeCIDR, "serviceCIDR": &conf.ServiceCIDR, "interface": &conf.MasterInterface}[tc.field] = tc.value
			if batch, err := natBatch(conf); err == nil || !strings.Contains(err.Error(), tc.field) || batch != "" {
				t.Fatalf("natBatch = %q, %v", batch, err)
			}
		})
	}
}

func TestNATCommand(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	file := filepath.Join(dir, "batch")
	t.Setenv("BATCH", file)
	if err := applyNAT(t.Context(), "clean", deleteNATBatch); !errors.Is(err, exec.ErrNotFound) {
		t.Fatalf("expected missing nft error, got %v", err)
	}
	const fake = `#!/bin/sh
[ "$#" = 2 ] && [ "$1" = -f ] && [ "$2" = - ] || exit 99
/bin/cat > "$BATCH"
if [ "$FAIL" = yes ]; then
    printf 'Permission denied\n' >&2
    /usr/bin/head -c 131072 /dev/zero >&2
    exit 42
fi
`
	if err := os.WriteFile(filepath.Join(dir, "nft"), []byte(fake), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAIL", "no")
	if err := applyNAT(t.Context(), "clean", deleteNATBatch); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(file); err != nil || string(got) != "add table ip xnet_nat\ndelete table ip xnet_nat\n" {
		t.Fatalf("cleanup batch = %q, %v", got, err)
	}
	t.Setenv("FAIL", "yes")
	err := applyNAT(t.Context(), "configure", "test batch\n")
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 42 ||
		!strings.Contains(err.Error(), "configure ip xnet_nat") || !strings.Contains(err.Error(), "Permission denied") || len(err.Error()) > 70*1024 {
		t.Fatalf("expected contextual exit error with bounded stderr, got %T (%.200q)", err, err)
	}
}
