package datapath

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/zjp2000/xnet/internal/subnet"
)

// Adding first makes deletion idempotent without hiding nft errors.
const deleteNATBatch = "add table ip xnet_nat\ndelete table ip xnet_nat\n"

func natBatch(conf subnet.Config) (string, error) {
	pod, err := subnet.ParseIPv4CIDR("podCIDR", conf.PodCIDR)
	if err != nil {
		return "", err
	}
	node, err := subnet.ParseIPv4CIDR("nodeCIDR", conf.NodeCIDR)
	if err != nil {
		return "", err
	}
	service, err := subnet.ParseIPv4CIDR("serviceCIDR", conf.ServiceCIDR)
	if err != nil {
		return "", err
	}
	parent := conf.MasterInterface
	if parent == "" || len(parent) >= unix.IFNAMSIZ || parent == "." || parent == ".." || strings.ContainsAny(parent, `/:"\*`) ||
		strings.ContainsFunc(parent, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return "", fmt.Errorf("cannot express master interface %q as an exact nft oifname", parent)
	}
	return deleteNATBatch + fmt.Sprintf(`add table ip xnet_nat
add chain ip xnet_nat postrouting { type nat hook postrouting priority 110; policy accept; }
add rule ip xnet_nat postrouting ip saddr %[1]s ip daddr != %[2]s oifname "%[3]s" fib saddr type != local ct original ip daddr != %[4]s counter masquerade
add rule ip xnet_nat postrouting ip saddr %[1]s ip daddr %[1]s oifname "%[5]s" ct original ip daddr %[4]s counter masquerade
`, node, pod, parent, service, deviceName), nil
}

func applyNAT(ctx context.Context, action, script string) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "nft", "-f", "-")
	cmd.Stdin = strings.NewReader(script)
	// Output captures only a bounded prefix and suffix of stderr on failure.
	if _, err := cmd.Output(); err != nil {
		if exit, ok := err.(*exec.ExitError); ok {
			return fmt.Errorf("%s ip xnet_nat (nft -f -): %w: %s", action, err, strings.TrimSpace(string(exit.Stderr)))
		}
		return fmt.Errorf("%s ip xnet_nat (nft -f -): %w", action, err)
	}
	return nil
}
