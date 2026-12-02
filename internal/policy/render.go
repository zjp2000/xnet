package policy

import (
	"fmt"

	"github.com/zjp2000/xnet/internal/policy/endpoint"
)

var dispatch = [...]string{"ingress_dispatch", "egress_dispatch"}
var chainName = [...]string{"incoming", "outgoing"}

func newNFTState() nftState {
	return nftState{chains: make(map[string]*nftChain), sets: make(map[string]nftSet)}
}

func (s nftState) chain(name, hook string) {
	s.chains[name] = &nftChain{hook: hook}
}

func (s nftState) rule(name, format string, args ...any) {
	chain := s.chains[name]
	chain.rules = append(chain.rules, fmt.Sprintf(format, args...))
}

func (s nftState) policyChain(name string, dir direction, p *namespaceRules, forceIsolation bool) {
	s.chain(name, "")
	if !forceIsolation {
		if p == nil || p.isolated[dir] == "" {
			s.rule(name, "return")
			return
		}
		s.rule(name, "%s != @%s return", targetAddr[dir], p.isolated[dir])
	}
	s.rule(name, "ct direction reply ct state { established, related } return")
	if p != nil {
		s.chains[name].rules = append(s.chains[name].rules, p.allow[dir]...)
	}
	s.rule(name, "counter drop")
}

func (s *policyIndex) hostRules(pool string) nftState {
	state := newNFTState()
	for _, p := range s.programs {
		for name, typ := range p.sets {
			state.sets[name] = nftSet{kind: "set", typ: typ, elements: s.sets[name].host}
		}
	}
	for _, dir := range []direction{ingress, egress} {
		state.sets[dispatch[dir]] = nftSet{kind: "map", typ: "ipv4_addr : verdict", elements: &elements{entries: make(map[string]string)}}
		state.chain(chainName[dir], "")
		state.rule(chainName[dir], "%s vmap @%s", targetAddr[dir], dispatch[dir])
		// Unregistered or rejected Pod IPs must not inherit another Pod's policy.
		state.rule(chainName[dir], "counter drop")
		for namespace, p := range s.programs {
			if p.isolated[dir] != "" {
				state.policyChain(objectName(chainName[dir], namespace), dir, p, false)
			}
		}
	}
	for ip, pod := range s.pods {
		if !pod.local {
			continue
		}
		namespace := pod.pod.Namespace
		p := s.programs[namespace]
		for _, dir := range []direction{ingress, egress} {
			verdict := "return"
			if p != nil && p.isolated[dir] != "" {
				verdict = "goto " + objectName(chainName[dir], namespace)
			}
			state.sets[dispatch[dir]].elements.entries[ip.String()] = verdict
		}
	}
	state.chain("host_in", "input")
	state.chain("host_fwd", "forward")
	state.chain("host_out", "output")
	state.rule("host_in", "ip daddr %s jump incoming", pool)
	state.rule("host_fwd", "ip daddr %s jump incoming", pool)
	state.rule("host_out", "ip saddr %s fib daddr type != local jump outgoing", pool)
	// OUTPUT is after Service DNAT but before XNet's local hairpin SNAT.
	state.rule("host_out", "ip saddr %s ip daddr %s jump incoming", pool, pool)
	return state
}

func (s *policyIndex) podRules(pool string, ep endpoint.Endpoint, approved bool) nftState {
	state := newNFTState()
	var p *namespaceRules
	if approved {
		p = s.programs[ep.Namespace]
	}
	if p != nil {
		for name, typ := range p.sets {
			// These hooks only enforce same-node direct traffic.
			state.sets[name] = nftSet{kind: "set", typ: typ, elements: s.sets[name].local}
		}
	}
	state.policyChain("incoming", ingress, p, !approved)
	state.policyChain("outgoing", egress, p, !approved)
	state.chain("pod_in", "input")
	state.chain("pod_out", "output")
	state.rule("pod_in", "iifname %q meta nfproto ipv6 drop", ep.IfName)
	state.rule("pod_out", "oifname %q meta nfproto ipv6 drop", ep.IfName)
	state.rule("pod_out", "oifname %q ip saddr != %s counter drop", ep.IfName, ep.IP)
	state.rule("pod_in", "iifname %q ip saddr %s jump incoming", ep.IfName, pool)
	state.rule("pod_out", "oifname %q ip daddr %s jump outgoing", ep.IfName, pool)
	return state
}
