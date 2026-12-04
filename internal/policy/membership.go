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
	key, hint           string
	usesNamespaceLabels bool
	matches             func(podIP, map[string]labels.Set) bool
}

type policySet struct {
	match       podMatch
	port        string
	proto       core.Protocol
	host, local *elements // immutable after publication to an nftState
	users       int       // namespace programs sharing this set
}

type policyIndex struct {
	programs    map[string]*namespaceRules
	sets        policySets
	pods        map[netip.Addr]podIP
	byNamespace map[string]map[netip.Addr]podIP
	namespaces  map[string]labels.Set
	verdicts    [2]*elements
}

// Each input contains only changed keys. A nil namespace or empty policy list removes that entry.
func (s *policyIndex) update(pods map[netip.Addr]podIP, nsUpdates map[string]labels.Set, policies map[string][]*networking.NetworkPolicy) {
	if s.pods == nil {
		s.pods = make(map[netip.Addr]podIP)
		s.byNamespace = make(map[string]map[netip.Addr]podIP)
		s.namespaces = make(map[string]labels.Set)
		s.programs = make(map[string]*namespaceRules)
		s.sets = make(policySets)
	}
	changes := make(map[netip.Addr]podChange)
	verdictIPs := make(map[netip.Addr]struct{})
	for ip, next := range pods {
		old := s.pods[ip]
		if old.pod == nil && next.pod == nil || old.pod != nil && next.pod != nil &&
			old.local == next.local && old.pod.Namespace == next.pod.Namespace && old.pod.Name == next.pod.Name && !podPolicyChanged(old.pod, next.pod) {
			continue
		}
		changes[ip] = podChange{old: old, next: next}
		if old.local || next.local {
			verdictIPs[ip] = struct{}{}
		}
		if old.pod != nil {
			namespace := old.pod.Namespace
			delete(s.byNamespace[namespace], ip)
			if len(s.byNamespace[namespace]) == 0 {
				delete(s.byNamespace, namespace)
			}
		}
		if next.pod == nil {
			delete(s.pods, ip)
		} else {
			namespace := next.pod.Namespace
			if s.byNamespace[namespace] == nil {
				s.byNamespace[namespace] = make(map[netip.Addr]podIP)
			}
			s.byNamespace[namespace][ip] = next
			s.pods[ip] = next
		}
	}
	namespaces := s.namespaces
	if len(nsUpdates) != 0 {
		namespaces = maps.Clone(s.namespaces)
		for namespace, next := range nsUpdates {
			if next == nil {
				delete(namespaces, namespace)
			} else {
				namespaces[namespace] = next
			}
			for ip, pod := range s.byNamespace[namespace] {
				if _, changed := changes[ip]; !changed {
					changes[ip] = podChange{old: pod, next: pod, namespaceOnly: true}
				}
			}
		}
	}
	if len(changes) != 0 {
		// shortcut: scan active selectors for changed Pods; index selector candidates if churn makes this expensive.
		for _, set := range s.sets {
			set.update(changes, s.namespaces, namespaces)
		}
	}
	s.namespaces = namespaces
	for namespace, list := range policies {
		old := s.programs[namespace]
		s.replacePolicies(namespace, list)
		next := s.programs[namespace]
		if old.directions() != next.directions() {
			for ip, pod := range s.byNamespace[namespace] {
				if pod.local {
					verdictIPs[ip] = struct{}{}
				}
			}
		}
	}
	s.updateVerdicts(verdictIPs)
}

func (s *policyIndex) updateVerdicts(ips map[netip.Addr]struct{}) {
	for dir, previous := range s.verdicts {
		var next *elements
		for ip := range ips {
			var verdict string
			if pod := s.pods[ip]; pod.local {
				verdict = "return"
				if program := s.programs[pod.pod.Namespace]; program != nil && program.isolated[dir] != "" {
					verdict = "goto " + namespaceObjectName(chainName[dir], pod.pod.Namespace)
				}
			}
			key := ip.String()
			if previous.entriesOrEmpty()[key] == verdict {
				continue
			}
			if next == nil {
				next = copyElements(previous)
			}
			if verdict == "" {
				delete(next.entries, key)
			} else {
				next.entries[key] = verdict
			}
		}
		if next != nil {
			s.verdicts[dir] = next
		}
	}
}

type podChange struct {
	old, next     podIP
	namespaceOnly bool
}

func (s *policySet) update(changes map[netip.Addr]podChange, beforeNS, afterNS map[string]labels.Set) {
	var host, local *elements
	for _, change := range changes {
		if change.namespaceOnly && !s.match.usesNamespaceLabels {
			continue
		}
		before := s.memberKeys(change.old, beforeNS)
		after := s.memberKeys(change.next, afterNS)
		host = updateMembers(host, s.host, before, after)
		// Pod netns rules only see same-node Pod traffic.
		if !change.old.local {
			before = nil
		}
		if !change.next.local {
			after = nil
		}
		local = updateMembers(local, s.local, before, after)
	}
	if host != nil {
		s.host = host
	}
	if local != nil {
		s.local = local
	}
}

func (s *policySet) seed(pods map[netip.Addr]podIP, namespaces map[string]labels.Set) {
	for _, pod := range pods {
		keys := s.memberKeys(pod, namespaces)
		s.host = updateMembers(s.host, nil, nil, keys)
		if pod.local {
			s.local = updateMembers(s.local, nil, nil, keys)
		}
	}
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
		next = copyElements(previous)
	}
	for _, key := range before {
		delete(next.entries, key)
	}
	for _, key := range after {
		next.entries[key] = ""
	}
	return next
}

func copyElements(previous *elements) *elements {
	entries := previous.entriesOrEmpty()
	next := &elements{entries: make(map[string]string, len(entries))}
	maps.Copy(next.entries, entries)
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
