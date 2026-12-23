package policy

import (
	"cmp"
	"crypto/sha256"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	core "k8s.io/api/core/v1"
	networking "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/intstr"
)

type direction int

const (
	ingress direction = iota
	egress
)

var targetAddr = [...]string{"ip daddr", "ip saddr"}
var peerAddr = [...]string{"ip saddr", "ip daddr"}

type policyRules struct {
	allow []string
	sets  map[string]string // name -> nft type
}

type policySets map[string]*policySet

type compiledPolicy struct {
	groups   map[string]*policyRules
	sets     policySets
	verdicts [2]*elements // also the per-IP directional bindings; absent is not bypass
}

func newPolicyRules() *policyRules {
	return &policyRules{sets: make(map[string]string)}
}

func compile(s *snapshot) *compiledPolicy {
	result := &compiledPolicy{groups: make(map[string]*policyRules), sets: make(policySets)}
	for dir := range result.verdicts {
		result.verdicts[dir] = &elements{entries: make(map[string]string)}
	}
	local := make(map[string][]podIP)
	for _, p := range s.pods {
		if p.local {
			local[p.pod.Namespace] = append(local[p.pod.Namespace], p)
			for _, verdicts := range result.verdicts {
				verdicts.entries[p.ip.String()] = "return"
			}
		}
	}
	for _, namespace := range slices.Sorted(maps.Keys(local)) {
		result.bindNamespace(namespace, local[namespace], s.policies[namespace])
	}
	// Only active fragments contributed sets. Populate each shared definition once.
	for _, set := range result.sets {
		set.buildMembers(s.pods, s.namespaces)
	}
	return result
}

var groupPrefix = [...]string{"ig", "eg"}

func (c *compiledPolicy) bindNamespace(namespace string, pods []podIP, policies []*networking.NetworkPolicy) {
	if len(policies) == 0 {
		return
	}
	policies = slices.Clone(policies)
	slices.SortFunc(policies, func(a, b *networking.NetworkPolicy) int { return cmp.Compare(a.Name, b.Name) })
	selectors := make([]labels.Selector, len(policies))
	for i, policy := range policies {
		selector, err := metav1.LabelSelectorAsSelector(&policy.Spec.PodSelector)
		if err != nil {
			// Validate all targets before producing any allows, even for unselected policies.
			for dir := range c.verdicts {
				name := objectName(groupPrefix[dir], "invalid")
				if c.groups[name] == nil {
					c.groups[name] = newPolicyRules()
				}
				for _, pod := range pods {
					c.verdicts[dir].entries[pod.ip.String()] = "goto " + name
				}
			}
			return
		}
		selectors[i] = selector
	}

	bindings := make([][2][]string, len(pods))
	fragments := [2]map[string]*policyRules{make(map[string]*policyRules), make(map[string]*policyRules)}
	for i, policy := range policies {
		var selected []int
		for j, pod := range pods {
			if selectors[i].Matches(labels.Set(pod.pod.Labels)) {
				selected = append(selected, j)
			}
		}
		if len(selected) == 0 {
			continue
		}
		spec := &policy.Spec
		defaultTypes := len(spec.PolicyTypes) == 0
		target := localMatch(namespace, selectors[i]) // only needed by ingress named ports
		if defaultTypes || slices.Contains(spec.PolicyTypes, networking.PolicyTypeIngress) {
			p := newPolicyRules()
			for _, rule := range spec.Ingress {
				c.sets.addAllows(p, ingress, target, namespace, rule.From, rule.Ports)
			}
			fragments[ingress][policy.Name] = p
			for _, j := range selected {
				bindings[j][ingress] = append(bindings[j][ingress], policy.Name)
			}
		}
		if slices.Contains(spec.PolicyTypes, networking.PolicyTypeEgress) || (defaultTypes && len(spec.Egress) > 0) {
			p := newPolicyRules()
			for _, rule := range spec.Egress {
				c.sets.addAllows(p, egress, target, namespace, rule.To, rule.Ports)
			}
			fragments[egress][policy.Name] = p
			for _, j := range selected {
				bindings[j][egress] = append(bindings[j][egress], policy.Name)
			}
		}
	}
	for i, pod := range pods {
		for dir, names := range bindings[i] {
			if len(names) == 0 {
				continue
			}
			names = slices.Compact(names) // already in policy name order
			// Quoted namespace and quoted name list encode the full policy identities.
			name := objectName(groupPrefix[dir], fmt.Sprintf("%q/%q", namespace, names))
			if c.groups[name] == nil {
				group := newPolicyRules()
				for _, id := range names {
					fragment := fragments[dir][id]
					group.allow = append(group.allow, fragment.allow...)
					maps.Copy(group.sets, fragment.sets)
				}
				slices.Sort(group.allow)
				group.allow = slices.Compact(group.allow)
				c.groups[name] = group
			}
			c.verdicts[dir].entries[pod.ip.String()] = "goto " + name
		}
	}
}

func objectName(prefix, key string) string {
	hash := sha256.Sum256([]byte(key))
	return fmt.Sprintf("%s_%x", prefix, hash[:16])
}

func setNameHint(value string) string {
	hint := strings.Join(strings.FieldsFunc(value, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-')
	}), "_")
	return strings.TrimRight(hint[:min(len(hint), 48)], "_")
}

func (s policySets) useSet(p *policyRules, prefix string, match podMatch, proto core.Protocol, port string) string {
	prefix += "_" + setNameHint(match.hint)
	kind := "ipv4_addr"
	if port != "" {
		prefix += "_" + strings.ToLower(string(proto)) + "_" + setNameHint(port)
		kind += " . inet_proto . inet_service"
	}
	// Only the full semantic key can distinguish selectors with the same readable hint.
	name := objectName(prefix, fmt.Sprintf("%q/%q/%q", match.key, proto, port))
	if _, ok := s[name]; !ok {
		s[name] = &policySet{match: match, proto: proto, port: port}
	}
	p.sets[name] = kind
	return name
}

func localMatch(namespace string, selector labels.Selector) podMatch {
	text := selector.String()
	return podMatch{
		key:  fmt.Sprintf("%q/%q", namespace, text),
		hint: namespace + "_" + text,
		matches: func(p podIP, _ map[string]labels.Set) bool {
			return p.local && p.pod.Namespace == namespace && selector.Matches(labels.Set(p.pod.Labels))
		},
	}
}

type peerMatch struct {
	podMatch
	literal string // nft address expression for IPBlock
}

func selectPeer(peer networking.NetworkPolicyPeer, namespace, address string) peerMatch {
	if peer.IPBlock != nil {
		if peer.PodSelector != nil || peer.NamespaceSelector != nil {
			return peerMatch{}
		}
		return selectIPBlock(peer.IPBlock, address)
	}
	if peer.PodSelector == nil && peer.NamespaceSelector == nil {
		return peerMatch{}
	}
	podSelector := labels.Everything()
	if peer.PodSelector != nil {
		var err error
		podSelector, err = metav1.LabelSelectorAsSelector(peer.PodSelector)
		if err != nil {
			return peerMatch{}
		}
	}
	podText := podSelector.String()
	if peer.NamespaceSelector == nil {
		return peerMatch{podMatch: podMatch{
			key:  fmt.Sprintf("scope:%q/%q", namespace, podText),
			hint: namespace + "_" + podText,
			matches: func(p podIP, _ map[string]labels.Set) bool {
				return p.pod.Namespace == namespace && podSelector.Matches(labels.Set(p.pod.Labels))
			},
		}}
	}
	nsSelector, err := metav1.LabelSelectorAsSelector(peer.NamespaceSelector)
	if err != nil {
		return peerMatch{}
	}
	nsText := nsSelector.String()
	return peerMatch{podMatch: podMatch{
		key:  fmt.Sprintf("selectors:%q/%q", nsText, podText),
		hint: "ns_" + cmp.Or(nsText, "all") + "_pods_" + cmp.Or(podText, "all"),
		matches: func(p podIP, ns map[string]labels.Set) bool {
			nsLabels, found := ns[p.pod.Namespace]
			return found && nsSelector.Matches(nsLabels) && podSelector.Matches(labels.Set(p.pod.Labels))
		},
	}}
}

func selectIPBlock(block *networking.IPBlock, address string) peerMatch {
	cidr, err := netip.ParsePrefix(block.CIDR)
	if err != nil || !cidr.Addr().Is4() {
		return peerMatch{}
	}
	cidr = cidr.Masked()
	var except []netip.Prefix
	for _, entry := range block.Except {
		prefix, err := netip.ParsePrefix(entry)
		if err != nil || !cidr.Contains(prefix.Masked().Addr()) || prefix.Bits() <= cidr.Bits() {
			return peerMatch{}
		}
		except = append(except, prefix.Masked())
	}
	slices.SortFunc(except, netip.Prefix.Compare)
	except = slices.Compact(except)
	key, literal := "cidr:"+cidr.String(), address+" "+cidr.String()+" "
	for _, prefix := range except {
		key += "/" + prefix.String()
		literal += address + " != " + prefix.String() + " "
	}
	return peerMatch{podMatch: podMatch{key: key, hint: "cidr_" + cidr.String(), matches: func(p podIP, _ map[string]labels.Set) bool {
		return cidr.Contains(p.ip) && !slices.ContainsFunc(except, func(n netip.Prefix) bool { return n.Contains(p.ip) })
	}}, literal: literal}
}

func (s policySets) addAllows(p *policyRules, dir direction, target podMatch, namespace string, peers []networking.NetworkPolicyPeer, ports []networking.NetworkPolicyPort) {
	if len(peers) == 0 {
		anyPeer := peerMatch{podMatch: podMatch{key: "any", hint: "any", matches: func(podIP, map[string]labels.Set) bool { return true }}}
		s.addPeerAllows(p, dir, target, anyPeer, ports)
		return
	}
	for _, peer := range peers {
		match := selectPeer(peer, namespace, peerAddr[dir])
		if match.matches != nil {
			s.addPeerAllows(p, dir, target, match, ports)
		}
	}
}

func (s policySets) addPeerAllows(p *policyRules, dir direction, target podMatch, peer peerMatch, ports []networking.NetworkPolicyPort) {
	peerExpr := func() string {
		if peer.literal != "" || peer.key == "any" {
			return peer.literal
		}
		return peerAddr[dir] + " @" + s.useSet(p, "peer", peer.podMatch, "", "") + " "
	}
	add := func(expr string) {
		p.allow = append(p.allow, expr+"return")
	}
	if len(ports) == 0 {
		add(peerExpr())
	}
	for _, port := range ports {
		proto := core.ProtocolTCP
		if port.Protocol != nil {
			proto = *port.Protocol
		}
		if proto != core.ProtocolTCP && proto != core.ProtocolUDP && proto != core.ProtocolSCTP {
			continue
		}
		protoName := strings.ToLower(string(proto))
		switch {
		case port.Port == nil && port.EndPort == nil:
			add(peerExpr() + "meta l4proto " + protoName + " ")
		case port.Port != nil && port.Port.Type == intstr.Int:
			start, end := port.Port.IntVal, port.Port.IntVal
			if port.EndPort != nil {
				end = *port.EndPort
			}
			if start < 1 || end < start || end > 65535 {
				continue
			}
			number := strconv.Itoa(int(start))
			if end != start {
				number += "-" + strconv.Itoa(int(end))
			}
			add(peerExpr() + protoName + " dport " + number + " ")
		case port.Port != nil && port.Port.Type == intstr.String && port.Port.StrVal != "" && port.EndPort == nil:
			// Named ports belong to the destination: the target on ingress, the peer on egress.
			l4 := "meta l4proto " + protoName + " "
			const tuple = " . meta l4proto . th dport @"
			if dir == ingress {
				name := s.useSet(p, "target_port", target, proto, port.Port.StrVal)
				add(l4 + targetAddr[dir] + tuple + name + " " + peerExpr())
			} else {
				name := s.useSet(p, "peer_port", peer.podMatch, proto, port.Port.StrVal)
				add(l4 + peerAddr[dir] + tuple + name + " ")
			}
		}
	}
}
