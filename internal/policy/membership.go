package policy

import (
	"fmt"
	"net/netip"
	"strings"

	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
)

type policySets map[string]*policySet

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

func (s policySets) buildMembers(snapshot *snapshot) {
	for _, set := range s {
		set.buildMembers(snapshot.pods, snapshot.namespaces)
	}
}

type policySet struct {
	match       podMatch
	port        string
	proto       core.Protocol
	host, local *elements // immutable after publication to an nftState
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
