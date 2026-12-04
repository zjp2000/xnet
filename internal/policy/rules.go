package policy

import (
	"cmp"
	"crypto/sha256"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	core "k8s.io/api/core/v1"
	networking "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation"
)

type direction int

const (
	ingress direction = iota
	egress
)

var targetAddr = [...]string{"ip daddr", "ip saddr"}
var peerAddr = [...]string{"ip saddr", "ip daddr"}

type namespaceRules struct {
	allow    [2][]string
	isolated [2]string
	sets     map[string]string // name -> nft type
}

func (p *namespaceRules) directions() [2]string {
	if p == nil {
		return [2]string{}
	}
	return p.isolated
}

type policySets map[string]*policySet

func objectName(prefix, key string) string {
	hash := sha256.Sum256([]byte(key))
	return fmt.Sprintf("%s_%x", prefix, hash[:16])
}

func namespaceObjectName(prefix, namespace string) string {
	if len(validation.IsDNS1123Label(namespace)) == 0 {
		return prefix + "_" + namespace
	}
	return objectName(prefix+"_", namespace)
}

func setNameHint(value string) string {
	hint := strings.Join(strings.FieldsFunc(value, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-')
	}), "_")
	return strings.TrimRight(hint[:min(len(hint), 48)], "_")
}

func (s policySets) useSet(p *namespaceRules, prefix string, match podMatch, proto core.Protocol, port string) string {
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

func (s *policyIndex) replacePolicies(namespace string, policies []*networking.NetworkPolicy) {
	old := s.programs[namespace]
	var used map[string]string
	if len(policies) == 0 {
		delete(s.programs, namespace)
	} else {
		slices.SortFunc(policies, func(a, b *networking.NetworkPolicy) int { return cmp.Compare(a.Name, b.Name) })
		definitions := make(policySets)
		program := definitions.compileNamespace(namespace, policies)
		used = program.sets
		for name := range used {
			// Unlike selector set names, isolation set names don't encode their selector union.
			isolation := slices.Contains(program.isolated[:], name)
			set := s.sets[name]
			if isolation || set == nil {
				fresh := definitions[name]
				if set != nil {
					fresh.users = set.users
				}
				candidates := s.pods
				if isolation {
					candidates = s.byNamespace[namespace]
				}
				fresh.seed(candidates, s.namespaces)
				s.sets[name], set = fresh, fresh
			}
			if old == nil || old.sets[name] == "" {
				set.users++
			}
		}
		s.programs[namespace] = program
	}
	if old != nil {
		for name := range old.sets {
			if used[name] == "" {
				if set := s.sets[name]; set.users == 1 {
					delete(s.sets, name)
				} else {
					set.users--
				}
			}
		}
	}
}

func (s policySets) compileNamespace(namespace string, policies []*networking.NetworkPolicy) *namespaceRules {
	program := &namespaceRules{sets: make(map[string]string)}
	var targets [2][]podMatch
	for _, policy := range policies {
		spec := &policy.Spec
		selector, err := metav1.LabelSelectorAsSelector(&spec.PodSelector)
		if err != nil {
			// An invalid target selector must not silently remove isolation.
			program = &namespaceRules{sets: make(map[string]string)}
			all := localMatch(namespace, labels.Everything())
			targets = [2][]podMatch{{all}, {all}}
			break
		}
		target := localMatch(namespace, selector)
		defaultTypes := len(spec.PolicyTypes) == 0
		if defaultTypes || slices.Contains(spec.PolicyTypes, networking.PolicyTypeIngress) {
			targets[ingress] = append(targets[ingress], target)
			for _, rule := range spec.Ingress {
				s.addAllows(program, ingress, target, namespace, rule.From, rule.Ports)
			}
		}
		if slices.Contains(spec.PolicyTypes, networking.PolicyTypeEgress) || (defaultTypes && len(spec.Egress) > 0) {
			targets[egress] = append(targets[egress], target)
			for _, rule := range spec.Egress {
				s.addAllows(program, egress, target, namespace, rule.To, rule.Ports)
			}
		}
	}
	for dir, matches := range targets {
		if len(matches) == 0 {
			continue
		}
		name := namespaceObjectName([...]string{"isolated_ingress", "isolated_egress"}[dir], namespace)
		program.isolated[dir], program.sets[name] = name, "ipv4_addr"
		s[name] = &policySet{match: podMatch{matches: func(p podIP, ns map[string]labels.Set) bool {
			return slices.ContainsFunc(matches, func(m podMatch) bool { return m.matches(p, ns) })
		}}}
		slices.Sort(program.allow[dir])
		program.allow[dir] = slices.Compact(program.allow[dir])
	}
	return program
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
		key:                 fmt.Sprintf("selectors:%q/%q", nsText, podText),
		hint:                "ns_" + cmp.Or(nsText, "all") + "_pods_" + cmp.Or(podText, "all"),
		usesNamespaceLabels: true,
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

func (s policySets) addAllows(p *namespaceRules, dir direction, target podMatch, namespace string, peers []networking.NetworkPolicyPeer, ports []networking.NetworkPolicyPort) {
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

func (s policySets) addPeerAllows(p *namespaceRules, dir direction, target podMatch, peer peerMatch, ports []networking.NetworkPolicyPort) {
	targetExpr := func() string {
		return targetAddr[dir] + " @" + s.useSet(p, "target", target, "", "") + " "
	}
	peerExpr := func() string {
		if peer.literal != "" || peer.key == "any" {
			return peer.literal
		}
		return peerAddr[dir] + " @" + s.useSet(p, "peer", peer.podMatch, "", "") + " "
	}
	add := func(expr string) {
		p.allow[dir] = append(p.allow[dir], expr+"return")
	}
	if len(ports) == 0 {
		add(targetExpr() + peerExpr())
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
			add(targetExpr() + peerExpr() + "meta l4proto " + protoName + " ")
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
			add(targetExpr() + peerExpr() + protoName + " dport " + number + " ")
		case port.Port != nil && port.Port.Type == intstr.String && port.Port.StrVal != "" && port.EndPort == nil:
			// Named ports belong to the destination: the target on ingress, the peer on egress.
			l4 := "meta l4proto " + protoName + " "
			const tuple = " . meta l4proto . th dport @"
			if dir == ingress {
				name := s.useSet(p, "target_port", target, proto, port.Port.StrVal)
				add(l4 + targetAddr[dir] + tuple + name + " " + peerExpr())
			} else {
				name := s.useSet(p, "peer_port", peer.podMatch, proto, port.Port.StrVal)
				add(targetExpr() + l4 + peerAddr[dir] + tuple + name + " ")
			}
		}
	}
}
