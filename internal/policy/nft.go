package policy

import (
	"context"
	"fmt"
	"net/netip"
	"os/exec"
	"strings"
	"time"

	"github.com/zjp2000/xnet/internal/policy/endpoint"
)

const table = "inet xnet_policy"

func replaceTable() *strings.Builder {
	b := new(strings.Builder)
	fmt.Fprintf(b, "add table %[1]s\ndelete table %[1]s\nadd table %[1]s\n", table)
	return b
}

func chain(b *strings.Builder, name, hook string) {
	fmt.Fprintf(b, "add chain %s %s", table, name)
	if hook != "" {
		fmt.Fprintf(b, " { type filter hook %s priority filter; policy accept; }", hook)
	}
	b.WriteByte('\n')
}

func rule(b *strings.Builder, name, format string, args ...any) {
	fmt.Fprintf(b, "add rule %s %s ", table, name)
	fmt.Fprintf(b, format, args...)
	b.WriteByte('\n')
}

func writeACL(b *strings.Builder, name string, allow []string) {
	chain(b, name, "")
	if allow == nil {
		rule(b, name, "return")
		return
	}
	rule(b, name, "ct direction reply ct state { established, related } return")
	for _, match := range allow {
		rule(b, name, "%sreturn", match)
	}
	rule(b, name, "counter drop")
}

type attachment struct {
	ip netip.Addr
	acl
}

func hostRules(pool string, endpoints []attachment) string {
	b := replaceTable()
	chain(b, "incoming", "")
	chain(b, "outgoing", "")
	for i, ep := range endpoints {
		in, out := fmt.Sprintf("in%d", i), fmt.Sprintf("out%d", i)
		writeACL(b, in, ep.ingress)
		writeACL(b, out, ep.egress)
		rule(b, "incoming", "ip daddr %s goto %s", ep.ip, in)
		rule(b, "outgoing", "ip saddr %s goto %s", ep.ip, out)
	}
	// Unregistered or rejected Pod IPs must not inherit another Pod's ACL.
	rule(b, "incoming", "counter drop")
	rule(b, "outgoing", "counter drop")
	chain(b, "host_in", "input")
	chain(b, "host_fwd", "forward")
	chain(b, "host_out", "output")
	rule(b, "host_in", "ip daddr %s jump incoming", pool)
	rule(b, "host_fwd", "ip daddr %s jump incoming", pool)
	rule(b, "host_out", "ip saddr %s fib daddr type != local jump outgoing", pool)
	// OUTPUT is after Service DNAT but before XNet's local hairpin SNAT.
	rule(b, "host_out", "ip saddr %s ip daddr %s jump incoming", pool, pool)
	return b.String()
}

func podRules(pool string, ep endpoint.Endpoint, acl acl) string {
	b := replaceTable()
	writeACL(b, "incoming", acl.ingress)
	writeACL(b, "outgoing", acl.egress)
	chain(b, "pod_in", "input")
	chain(b, "pod_out", "output")
	rule(b, "pod_in", "iifname %q meta nfproto ipv6 drop", ep.IfName)
	rule(b, "pod_out", "oifname %q meta nfproto ipv6 drop", ep.IfName)
	rule(b, "pod_out", "oifname %q ip saddr != %s counter drop", ep.IfName, ep.IP)
	// Only direct Pod-to-Pod traffic needs the Pod netns ACL. Other paths use the node ACL.
	rule(b, "pod_in", "iifname %q ip saddr %s jump incoming", ep.IfName, pool)
	rule(b, "pod_out", "oifname %q ip daddr %s jump outgoing", ep.IfName, pool)
	return b.String()
}

func applyRules(ctx context.Context, script string) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "nft", "-f", "-")
	cmd.Stdin = strings.NewReader(script)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("nft %s transaction: %w: %s", table, err, strings.TrimSpace(string(out)))
	}
	return nil
}
