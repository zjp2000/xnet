package policy

import "github.com/zjp2000/xnet/internal/policy/endpoint"

var dispatch = [...]string{"ingress_by_pod_ip", "egress_by_pod_ip"}
var chainName = [...]string{"incoming", "outgoing"}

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
	for name, p := range s.groups {
		state.policyChain(name, &p.policyRules, false)
		for name, typ := range p.sets {
			state.sets[name] = nftSet{kind: "set", typ: typ, elements: s.sets[name].host}
		}
	}
	var entries [2]map[string]string
	for dir := range entries {
		entries[dir] = make(map[string]string, len(s.bindings))
	}
	for ip, binding := range s.bindings {
		key := ip.String()
		for dir, group := range binding {
			verdict := "return"
			if group != nil {
				verdict = "goto " + group.name
			}
			entries[dir][key] = verdict
		}
	}
	for dir, entries := range entries {
		state.sets[dispatch[dir]] = nftSet{kind: "map", typ: "ipv4_addr : verdict", elements: &elements{entries: entries}}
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

// A nil binding forces isolation; a present binding with a nil group bypasses that direction.
func (s *compiledPolicy) podRules(pool string, ep endpoint.Endpoint, binding *podBinding) nftState {
	state := newNFTState()
	var groups podBinding
	if binding != nil {
		groups = *binding
	}
	for dir, group := range groups {
		var rules *policyRules
		if group != nil {
			rules = &group.policyRules
			for name, typ := range group.sets {
				// These hooks only enforce same-node direct traffic.
				state.sets[name] = nftSet{kind: "set", typ: typ, elements: s.sets[name].local}
			}
		}
		state.policyChain(chainName[dir], rules, binding == nil)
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
