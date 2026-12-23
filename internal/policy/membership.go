package policy

import (
	"fmt"
	"net/netip"
	"strings"

	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
)

type podMatch struct {
	key, hint string
	matches   func(podIP, map[string]labels.Set) bool
}

type policySet struct {
	match       podMatch
	port        string
	proto       core.Protocol
	host, local *elements // immutable after publication to an nftState
}

func (p *compiledPolicy) buildVerdicts(s *snapshot) {
	for dir := range p.verdicts {
		members := &elements{entries: make(map[string]string)}
		for ip, pod := range s.pods {
			if !pod.local {
				continue
			}
			verdict := "return"
			if program := p.programs[pod.pod.Namespace]; program != nil && program.isolated[dir] != "" {
				verdict = "goto " + namespaceObjectName(chainName[dir], pod.pod.Namespace)
			}
			members.entries[ip.String()] = verdict
		}
		p.verdicts[dir] = members
	}
}

func (s *policySet) buildMembers(pods map[netip.Addr]podIP, namespaces map[string]labels.Set) {
	s.host = &elements{entries: make(map[string]string)}
	s.local = &elements{entries: make(map[string]string)}
	for _, pod := range pods {
		for _, key := range s.memberKeys(pod, namespaces) {
			s.host.entries[key] = ""
			if pod.local {
				s.local.entries[key] = ""
			}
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
