package policy

import (
	"fmt"
	"net/netip"

	core "k8s.io/api/core/v1"
	networking "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/labels"

	"github.com/zjp2000/xnet/internal/policy/endpoint"
)

type podIP struct {
	pod   *core.Pod
	ip    netip.Addr
	local bool
}

// A snapshot holds read-only informer objects and verified endpoint identities for one reconciliation.
type snapshot struct {
	pods       map[netip.Addr]podIP
	namespaces map[string]labels.Set
	policies   map[string][]*networking.NetworkPolicy
	rejected   map[string]bool
}

// records contains only endpoints whose netns handles have been opened and verified.
func (c *controller) buildSnapshot(records map[string]endpoint.Endpoint) (*snapshot, error) {
	pods, err := c.podLister.List(labels.Everything())
	if err != nil {
		return nil, fmt.Errorf("list cached Pods: %w", err)
	}
	namespaces, err := c.namespaceLister.List(labels.Everything())
	if err != nil {
		return nil, fmt.Errorf("list cached Namespaces: %w", err)
	}
	policies, err := c.policyLister.List(labels.Everything())
	if err != nil {
		return nil, fmt.Errorf("list cached NetworkPolicies: %w", err)
	}

	s := &snapshot{
		pods:       make(map[netip.Addr]podIP),
		namespaces: make(map[string]labels.Set, len(namespaces)),
		policies:   make(map[string][]*networking.NetworkPolicy),
		rejected:   make(map[string]bool),
	}
	for _, namespace := range namespaces {
		set := labels.Set(namespace.Labels)
		if set == nil {
			set = labels.Set{}
		}
		s.namespaces[namespace.Name] = set
	}
	for _, policy := range policies {
		s.policies[policy.Namespace] = append(s.policies[policy.Namespace], policy)
	}

	localPods := make(map[string]*core.Pod)
	counts := make(map[netip.Addr]int)
	for _, pod := range pods {
		if pod.Spec.NodeName == c.node {
			localPods[pod.Namespace+"/"+pod.Name] = pod
		} else if ip := c.remoteIP(pod); ip.IsValid() {
			counts[ip]++
			s.pods[ip] = podIP{pod: pod, ip: ip}
		}
	}
	// No conflicting remote identity may supply selector-based allow rules.
	for ip, count := range counts {
		if count > 1 {
			delete(s.pods, ip)
		}
	}
	// Remote IPs are outside the local NodeCIDR; count local registrations independently.
	clear(counts)
	for _, ep := range records {
		counts[ep.IP]++
	}
	for path, ep := range records {
		pod := localPods[ep.Namespace+"/"+ep.Name]
		if pod == nil || string(pod.UID) != ep.UID {
			continue
		}
		if !safePod(pod) {
			s.rejected[path] = true
			continue
		}
		if s.namespaces[ep.Namespace] != nil && counts[ep.IP] == 1 {
			// The kubelet may not yet have published status.podIP during CNI ADD.
			s.pods[ep.IP] = podIP{pod: pod, ip: ep.IP, local: true}
		}
	}
	return s, nil
}

func (c *controller) remoteIP(pod *core.Pod) netip.Addr {
	if pod.Spec.NodeName != c.node && pod.Spec.NodeName != "" && !terminalPod(pod) {
		ip, err := netip.ParseAddr(pod.Status.PodIP)
		if err == nil && c.cluster.Contains(ip) && !c.local.Contains(ip) && safePod(pod) {
			return ip
		}
	}
	return netip.Addr{}
}
