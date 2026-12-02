package policy

import (
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"

	core "k8s.io/api/core/v1"
	networking "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/labels"
)

type podIP struct {
	pod   *core.Pod
	ip    netip.Addr
	local bool
}

type podMatch struct {
	key                 string
	usesNamespaceLabels bool
	matches             func(podIP, map[string]labels.Set) bool
}

type policySet struct {
	match       podMatch
	port        string
	proto       core.Protocol
	host, local *elements // immutable after publication to an nftState
}

type policyIndex struct {
	policies   []*networking.NetworkPolicy
	programs   map[string]*namespaceRules
	sets       map[string]*policySet
	pods       map[netip.Addr]podIP
	namespaces map[string]labels.Set
}

func (s *policyIndex) update(policies []*networking.NetworkPolicy, pods map[netip.Addr]podIP, namespaces map[string]labels.Set) {
	s.compilePoliciesIfChanged(policies)
	changes := s.podChanges(pods, namespaces)
	// shortcut: scan active selectors for changed Pods; index selector candidates if churn makes this expensive.
	for _, set := range s.sets {
		var host, local *elements
		for _, change := range changes {
			if change.namespaceOnly && !set.match.usesNamespaceLabels {
				continue
			}
			before := set.memberKeys(change.old, s.namespaces)
			after := set.memberKeys(change.next, namespaces)
			host = updateMembers(host, set.host, before, after)
			// Pod netns rules only see same-node Pod traffic.
			if !change.old.local {
				before = nil
			}
			if !change.next.local {
				after = nil
			}
			local = updateMembers(local, set.local, before, after)
		}
		if host != nil {
			set.host = host
		}
		if local != nil {
			set.local = local
		}
	}
	s.pods, s.namespaces = pods, namespaces
}

type podChange struct {
	old, next     podIP
	namespaceOnly bool
}

func (s *policyIndex) podChanges(pods map[netip.Addr]podIP, namespaces map[string]labels.Set) []podChange {
	var changes []podChange
	for ip, next := range pods {
		old, known := s.pods[ip]
		if !known || old.local != next.local || old.pod.Namespace != next.pod.Namespace || podPolicyChanged(old.pod, next.pod) {
			changes = append(changes, podChange{old: old, next: next})
			continue
		}
		namespace := next.pod.Namespace
		oldLabels, oldKnown := s.namespaces[namespace]
		newLabels, newKnown := namespaces[namespace]
		if oldKnown != newKnown || !maps.Equal(oldLabels, newLabels) {
			changes = append(changes, podChange{old: old, next: next, namespaceOnly: true})
		}
	}
	for ip, old := range s.pods {
		if _, ok := pods[ip]; !ok {
			changes = append(changes, podChange{old: old})
		}
	}
	return changes
}

func (s *policySet) memberKeys(p podIP, ns map[string]labels.Set) []string {
	if p.pod == nil || !s.match.matches(p, ns) {
		return nil
	}
	if s.port == "" {
		return []string{p.ip.String()}
	}
	var keys []string
	for _, port := range namedPorts(p.pod, s.port, s.proto) {
		keys = append(keys, fmt.Sprintf("%s . %s . %d", p.ip, strings.ToLower(string(s.proto)), port))
	}
	return keys
}

func updateMembers(next, previous *elements, before, after []string) *elements {
	if slices.Equal(before, after) {
		return next
	}
	// Copy once on the first change; previous is still used to generate the nft diff.
	if next == nil {
		next = &elements{entries: make(map[string]string)}
		if previous != nil {
			maps.Copy(next.entries, previous.entries)
		}
	}
	for _, key := range before {
		delete(next.entries, key)
	}
	for _, key := range after {
		next.entries[key] = ""
	}
	return next
}

func restartableInit(c core.Container) bool {
	return c.RestartPolicy != nil && *c.RestartPolicy == core.ContainerRestartPolicyAlways
}

func namedPorts(pod *core.Pod, name string, proto core.Protocol) (ports []int32) {
	add := func(c core.Container) {
		for _, p := range c.Ports {
			if p.Name == name && (p.Protocol == proto || p.Protocol == "" && proto == core.ProtocolTCP) && p.ContainerPort > 0 && p.ContainerPort <= 65535 {
				ports = append(ports, p.ContainerPort)
			}
		}
	}
	for _, c := range pod.Spec.Containers {
		add(c)
	}
	for _, c := range pod.Spec.InitContainers {
		if restartableInit(c) {
			add(c)
		}
	}
	return ports
}
