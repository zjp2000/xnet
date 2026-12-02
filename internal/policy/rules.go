package policy

import (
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
)

// nil means not isolated; non-nil (even empty) means default deny in that direction.
type acl struct{ ingress, egress []string }

var denyAll = acl{[]string{}, []string{}}

type podIP struct {
	pod *core.Pod
	ip  netip.Addr
}

type snapshot struct {
	pods       []podIP
	namespaces map[string]labels.Set
	policies   map[string][]*networking.NetworkPolicy
	peers      map[peerKey]peer // one cache per snapshot, keyed by immutable policy entries
}

func (s *snapshot) rules(pod *core.Pod) acl {
	if pod == nil {
		return denyAll
	}
	var out acl
	for _, policy := range s.policies[pod.Namespace] {
		selector, err := metav1.LabelSelectorAsSelector(&policy.Spec.PodSelector)
		if err != nil {
			return denyAll
		}
		if !selector.Matches(labels.Set(pod.Labels)) {
			continue
		}
		if slices.Contains(policy.Spec.PolicyTypes, networking.PolicyTypeIngress) || len(policy.Spec.PolicyTypes) == 0 {
			if out.ingress == nil {
				out.ingress = []string{}
			}
			for _, rule := range policy.Spec.Ingress {
				out.ingress = append(out.ingress, s.allow(rule.From, rule.Ports, pod, true)...)
			}
		}
		if slices.Contains(policy.Spec.PolicyTypes, networking.PolicyTypeEgress) || len(policy.Spec.PolicyTypes) == 0 && len(policy.Spec.Egress) > 0 {
			if out.egress == nil {
				out.egress = []string{}
			}
			for _, rule := range policy.Spec.Egress {
				out.egress = append(out.egress, s.allow(rule.To, rule.Ports, pod, false)...)
			}
		}
	}
	slices.Sort(out.ingress)
	slices.Sort(out.egress)
	out.ingress = slices.Compact(out.ingress)
	out.egress = slices.Compact(out.egress)
	return out
}

type peer struct {
	match string
	pods  []podIP
}

type peerKey struct {
	entry                *networking.NetworkPolicyPeer
	namespace, direction string
}

func (s *snapshot) selectPeer(p *networking.NetworkPolicyPeer, namespace, direction string) (out peer) {
	key := peerKey{p, namespace, direction}
	if cached, ok := s.peers[key]; ok {
		return cached
	}
	if s.peers == nil {
		s.peers = make(map[peerKey]peer)
	}
	defer func() { s.peers[key] = out }()

	if p.IPBlock != nil {
		cidr, err := netip.ParsePrefix(p.IPBlock.CIDR)
		if err != nil || !cidr.Addr().Is4() || p.PodSelector != nil || p.NamespaceSelector != nil {
			return peer{}
		}
		cidr = cidr.Masked()
		var except []netip.Prefix
		for _, entry := range p.IPBlock.Except {
			prefix, err := netip.ParsePrefix(entry)
			if err != nil || !cidr.Contains(prefix.Masked().Addr()) || prefix.Bits() <= cidr.Bits() {
				return peer{}
			}
			except = append(except, prefix.Masked())
		}
		out.match = direction + " " + cidr.String() + " "
		for _, prefix := range except {
			out.match += direction + " != " + prefix.String() + " "
		}
		for _, p := range s.pods {
			if cidr.Contains(p.ip) && !slices.ContainsFunc(except, func(n netip.Prefix) bool { return n.Contains(p.ip) }) {
				out.pods = append(out.pods, p)
			}
		}
		return out
	}
	if p.PodSelector == nil && p.NamespaceSelector == nil {
		return peer{}
	}
	podLabels, namespaceLabels := labels.Everything(), labels.Everything()
	var err error
	if p.PodSelector != nil {
		podLabels, err = metav1.LabelSelectorAsSelector(p.PodSelector)
		if err != nil {
			return peer{}
		}
	}
	if p.NamespaceSelector != nil {
		namespaceLabels, err = metav1.LabelSelectorAsSelector(p.NamespaceSelector)
		if err != nil {
			return peer{}
		}
	}
	for _, pIP := range s.pods {
		ns := pIP.pod.Namespace
		nsLabels, found := s.namespaces[ns]
		if (p.NamespaceSelector == nil && ns == namespace || p.NamespaceSelector != nil && found && namespaceLabels.Matches(nsLabels)) && podLabels.Matches(labels.Set(pIP.pod.Labels)) {
			out.pods = append(out.pods, pIP)
		}
	}
	if len(out.pods) != 0 {
		out.match = addressMatch(direction, out.pods)
	}
	return out
}

func addressMatch(direction string, pods []podIP) string {
	addrs := make([]string, 0, len(pods))
	for _, p := range pods {
		addrs = append(addrs, p.ip.String())
	}
	slices.Sort(addrs)
	return direction + " { " + strings.Join(slices.Compact(addrs), ", ") + " } "
}

func (s *snapshot) allow(peers []networking.NetworkPolicyPeer, ports []networking.NetworkPolicyPort, pod *core.Pod, ingress bool) []string {
	direction := "ip daddr"
	if ingress {
		direction = "ip saddr"
	}
	var selected []peer
	if len(peers) == 0 {
		selected = []peer{{pods: s.pods}}
	}
	for i := range peers {
		if group := s.selectPeer(&peers[i], pod.Namespace, direction); group.match != "" {
			selected = append(selected, group)
		}
	}
	var out []string
	for _, group := range selected {
		if len(ports) == 0 {
			out = append(out, group.match)
		}
		for _, p := range ports {
			proto := core.ProtocolTCP
			if p.Protocol != nil {
				proto = *p.Protocol
			}
			if proto != core.ProtocolTCP && proto != core.ProtocolUDP && proto != core.ProtocolSCTP {
				continue
			}
			protoName := strings.ToLower(string(proto))
			switch {
			case p.Port == nil && p.EndPort == nil:
				out = append(out, group.match+"meta l4proto "+protoName+" ")
			case p.Port != nil && p.Port.Type == intstr.Int:
				start, end := p.Port.IntVal, p.Port.IntVal
				if p.EndPort != nil {
					end = *p.EndPort
				}
				if start < 1 || end < start || end > 65535 {
					continue
				}
				port := strconv.Itoa(int(start))
				if end != start {
					port += "-" + strconv.Itoa(int(end))
				}
				out = append(out, group.match+protoName+" dport "+port+" ")
			case p.Port != nil && p.Port.Type == intstr.String && p.EndPort == nil:
				if ingress {
					for _, port := range namedPorts(pod, p.Port.StrVal, proto) {
						out = append(out, fmt.Sprintf("%s%s dport %d ", group.match, protoName, port))
					}
					continue
				}
				byPort := make(map[int32][]podIP)
				for _, dst := range group.pods {
					for _, port := range namedPorts(dst.pod, p.Port.StrVal, proto) {
						byPort[port] = append(byPort[port], dst)
					}
				}
				for port, pods := range byPort {
					out = append(out, fmt.Sprintf("%s%s dport %d ", addressMatch(direction, pods), protoName, port))
				}
			}
		}
	}
	return out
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

func safePod(p *core.Pod) bool {
	if p == nil || p.Spec.HostNetwork || len(p.Spec.Containers) == 0 {
		return false
	}
	// AF_PACKET can bypass IP OUTPUT; workloads must not hold NET_RAW or NET_ADMIN.
	safe := func(ctx *core.SecurityContext) bool {
		if ctx == nil || ctx.Privileged != nil && *ctx.Privileged || ctx.Capabilities == nil {
			return false
		}
		return slices.Contains(ctx.Capabilities.Drop, "ALL") && !slices.ContainsFunc(ctx.Capabilities.Add, func(capability core.Capability) bool {
			return capability != "NET_BIND_SERVICE"
		})
	}
	for _, containers := range [][]core.Container{p.Spec.InitContainers, p.Spec.Containers} {
		for _, c := range containers {
			if !safe(c.SecurityContext) {
				return false
			}
		}
	}
	for _, c := range p.Spec.EphemeralContainers {
		if !safe(c.SecurityContext) {
			return false
		}
	}
	return true
}
