package policy

import (
	"fmt"
	"strings"

	"github.com/zjp2000/xnet/internal/policy/endpoint"
)

var dispatch = [...]string{"ingress_by_pod_ip", "egress_by_pod_ip"}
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

func (s nftState) policyChain(name string, p *policyRules, forceIsolation bool) {
	s.chain(name, "")
	if p == nil && !forceIsolation {
		s.rule(name, "return")
		return
	}
	s.rule(name, "ct direction reply ct state { established, related } return")
	if p != nil {
		s.chains[name].rules = append(s.chains[name].rules, p.allow...)
	}
	s.rule(name, "counter drop")
}

func (s *compiledPolicy) hostRules(pool string) nftState {
	state := newNFTState()
	for group, p := range s.groups {
		state.policyChain(group, p, false)
		for name, typ := range p.sets {
			state.sets[name] = nftSet{kind: "set", typ: typ, elements: s.sets[name].host}
		}
	}
	for _, dir := range []direction{ingress, egress} {
		state.sets[dispatch[dir]] = nftSet{kind: "map", typ: "ipv4_addr : verdict", elements: s.verdicts[dir]}
		state.chain(chainName[dir], "")
		state.rule(chainName[dir], "%s vmap @%s", targetAddr[dir], dispatch[dir])
		// Unregistered or rejected Pod IPs must not inherit another Pod's policy.
		state.rule(chainName[dir], "counter drop")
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

func (s *compiledPolicy) podGroups(ep endpoint.Endpoint) (groups [2]*policyRules, ok bool) {
	for dir, verdicts := range s.verdicts {
		verdict := verdicts.entriesOrEmpty()[ep.IP.String()]
		if verdict == "return" {
			continue
		}
		name, ok := strings.CutPrefix(verdict, "goto ")
		if !ok || s.groups[name] == nil {
			return [2]*policyRules{}, false
		}
		groups[dir] = s.groups[name]
	}
	return groups, true
}

func (s *compiledPolicy) podRules(pool string, ep endpoint.Endpoint, approved bool) nftState {
	state := newNFTState()
	var programs [2]*policyRules
	if approved {
		// A missing binding is an internal inconsistency, not an unisolated Pod.
		programs, approved = s.podGroups(ep)
	}
	for dir, p := range programs {
		state.policyChain(chainName[dir], p, !approved)
		if p != nil {
			for name, typ := range p.sets {
				// These hooks only enforce same-node direct traffic.
				state.sets[name] = nftSet{kind: "set", typ: typ, elements: s.sets[name].local}
			}
		}
	}
	state.chain("pod_in", "input")
	state.chain("pod_out", "output")
	state.rule("pod_in", "iifname %q meta nfproto ipv6 drop", ep.IfName)
	state.rule("pod_out", "oifname %q meta nfproto ipv6 drop", ep.IfName)
	state.rule("pod_out", "oifname %q ip saddr != %s counter drop", ep.IfName, ep.IP)
	state.rule("pod_in", "iifname %q ip saddr %s jump incoming", ep.IfName, pool)
	state.rule("pod_out", "oifname %q ip daddr %s jump outgoing", ep.IfName, pool)
	return state
}
