package policy

import (
	"cmp"
	"crypto/sha256"
	"fmt"
	"maps"
	"net/netip"
	"slices"

	networking "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
)

type direction int

const (
	ingress direction = iota
	egress
)

var groupPrefix = [2]string{ingress: "ig", egress: "eg"}

type policyRules struct {
	allow []string
	sets  map[string]string // name -> nft type
}

type policyFragment struct {
	name string
	policyRules
}

type policyGroup struct {
	name string
	policyRules
}

type podFragments [2][]*policyFragment
type podBinding [2]*policyGroup

type compiledPolicy struct {
	groups   map[string]*policyGroup
	bindings map[netip.Addr]podBinding // absent is unconfirmed; a nil direction is unisolated
	sets     policySets
}

func compile(s *snapshot) *compiledPolicy {
	c := &compiledPolicy{
		groups:   make(map[string]*policyGroup),
		bindings: make(map[netip.Addr]podBinding),
		sets:     make(policySets),
	}
	local := make(map[string][]podIP)
	for _, pod := range s.pods {
		if pod.local {
			c.bindings[pod.ip] = podBinding{}
			namespace := pod.pod.Namespace
			if len(s.policies[namespace]) > 0 {
				local[namespace] = append(local[namespace], pod)
			}
		}
	}
	for namespace, pods := range local {
		c.bindNamespace(namespace, pods, s.policies[namespace])
	}
	c.sets.buildMembers(s)
	return c
}

func (c *compiledPolicy) bindNamespace(namespace string, pods []podIP, policies []*networking.NetworkPolicy) {
	policies = slices.Clone(policies)
	slices.SortStableFunc(policies, func(a, b *networking.NetworkPolicy) int { return cmp.Compare(a.Name, b.Name) })
	selectors := make([]labels.Selector, len(policies))
	for i, policy := range policies {
		selector, err := metav1.LabelSelectorAsSelector(&policy.Spec.PodSelector)
		if err != nil {
			// Validate even unselected policies before any allows or sets are produced.
			var deny podBinding
			for dir := range deny {
				name := objectName(groupPrefix[dir], fmt.Sprintf("%q/invalid", namespace))
				deny[dir] = &policyGroup{name: name}
				c.groups[name] = deny[dir]
			}
			for _, pod := range pods {
				c.bindings[pod.ip] = deny
			}
			return
		}
		selectors[i] = selector
	}

	fragments := make([]podFragments, len(pods))
	var selected []int
	for i, policy := range policies {
		selected = selected[:0]
		for j, pod := range pods {
			if selectors[i].Matches(labels.Set(pod.pod.Labels)) {
				selected = append(selected, j)
			}
		}
		if len(selected) == 0 {
			continue
		}
		for dir, fragment := range c.compilePolicy(policy, selectors[i]) {
			if fragment != nil {
				for _, j := range selected {
					fragments[j][dir] = append(fragments[j][dir], fragment)
				}
			}
		}
	}
	for i, pod := range pods {
		var binding podBinding
		for dir, parts := range fragments[i] {
			if len(parts) > 0 {
				binding[dir] = c.internGroup(namespace, direction(dir), parts)
			}
		}
		c.bindings[pod.ip] = binding
	}
}

func policyDirections(spec *networking.NetworkPolicySpec) [2]bool {
	defaultTypes := len(spec.PolicyTypes) == 0
	return [2]bool{
		ingress: defaultTypes || slices.Contains(spec.PolicyTypes, networking.PolicyTypeIngress),
		egress:  slices.Contains(spec.PolicyTypes, networking.PolicyTypeEgress) || defaultTypes && len(spec.Egress) > 0,
	}
}

func (c *compiledPolicy) compilePolicy(policy *networking.NetworkPolicy, selector labels.Selector) (fragments [2]*policyFragment) {
	spec := &policy.Spec
	for dir, enabled := range policyDirections(spec) {
		if !enabled {
			continue
		}
		fragment := &policyFragment{name: policy.Name, policyRules: policyRules{sets: make(map[string]string)}}
		fragments[dir] = fragment
		if direction(dir) == ingress {
			target := localMatch(policy.Namespace, selector) // Only used by ingress named ports.
			for _, rule := range spec.Ingress {
				c.sets.addAllows(&fragment.policyRules, ingress, target, policy.Namespace, rule.From, rule.Ports)
			}
		} else {
			for _, rule := range spec.Egress {
				c.sets.addAllows(&fragment.policyRules, egress, podMatch{}, policy.Namespace, rule.To, rule.Ports)
			}
		}
	}
	return fragments
}

func (c *compiledPolicy) internGroup(namespace string, dir direction, fragments []*policyFragment) *policyGroup {
	names := make([]string, len(fragments))
	for i, fragment := range fragments {
		names[i] = fragment.name
	}
	// Fragments are in policy name order. Quoting preserves full policy identities.
	name := objectName(groupPrefix[dir], fmt.Sprintf("%q/%q", namespace, names))
	if group := c.groups[name]; group != nil {
		return group
	}
	group := &policyGroup{name: name, policyRules: policyRules{sets: make(map[string]string)}}
	for _, fragment := range fragments {
		group.allow = append(group.allow, fragment.allow...)
		maps.Copy(group.sets, fragment.sets)
	}
	slices.Sort(group.allow)
	group.allow = slices.Compact(group.allow)
	c.groups[name] = group
	return group
}

func objectName(prefix, key string) string {
	hash := sha256.Sum256([]byte(key))
	return fmt.Sprintf("%s_%x", prefix, hash[:16])
}
