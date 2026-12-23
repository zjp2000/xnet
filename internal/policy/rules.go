package policy

import (
	"strconv"
	"strings"

	core "k8s.io/api/core/v1"
	networking "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

var targetAddr = [2]string{ingress: "ip daddr", egress: "ip saddr"}
var peerAddr = [2]string{ingress: "ip saddr", egress: "ip daddr"}

func (s policySets) addAllows(p *policyRules, dir direction, target podMatch, namespace string, peers []networking.NetworkPolicyPeer, ports []networking.NetworkPolicyPort) {
	if len(peers) == 0 {
		s.addPeerAllows(p, dir, target, anyPeer, ports)
		return
	}
	for _, peer := range peers {
		s.addPeerAllows(p, dir, target, selectPeer(peer, namespace), ports)
	}
}

func (s policySets) peerExpression(p *policyRules, dir direction, peer peerMatch) string {
	address := peerAddr[dir]
	switch peer.kind {
	case peerSelector:
		return address + " @" + s.useSet(p, "peer", peer.match, "", "") + " "
	case peerIPBlock:
		expr := address + " " + peer.cidr.String() + " "
		for _, prefix := range peer.except {
			expr += address + " != " + prefix.String() + " "
		}
		return expr
	default: // peerAny; invalid peers were discarded before rule generation
		return ""
	}
}

func (s policySets) addPeerAllows(p *policyRules, dir direction, target podMatch, peer peerMatch, ports []networking.NetworkPolicyPort) {
	if peer.kind == peerInvalid {
		return
	}
	peerExpr := func() string { return s.peerExpression(p, dir, peer) }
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
				name := s.useSet(p, "peer_port", peer.match, proto, port.Port.StrVal)
				add(l4 + peerAddr[dir] + tuple + name + " ")
			}
		}
	}
}
