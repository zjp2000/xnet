package policy

import (
	"cmp"
	"fmt"
	"net/netip"
	"slices"

	networking "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
)

type podMatch struct {
	key, hint string
	matches   func(podIP, map[string]labels.Set) bool
}

var anyPeer = peerMatch{kind: peerAny, match: podMatch{
	key: "any", hint: "any", matches: func(podIP, map[string]labels.Set) bool { return true },
}}

type peerKind uint8

const (
	peerInvalid peerKind = iota
	peerAny
	peerSelector
	peerIPBlock
)

type peerMatch struct {
	kind   peerKind
	match  podMatch
	cidr   netip.Prefix
	except []netip.Prefix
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

func selectPeer(peer networking.NetworkPolicyPeer, namespace string) peerMatch {
	if peer.IPBlock != nil {
		if peer.PodSelector != nil || peer.NamespaceSelector != nil {
			return peerMatch{}
		}
		return selectIPBlock(peer.IPBlock)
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
		return peerMatch{kind: peerSelector, match: podMatch{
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
	return peerMatch{kind: peerSelector, match: podMatch{
		key:  fmt.Sprintf("selectors:%q/%q", nsText, podText),
		hint: "ns_" + cmp.Or(nsText, "all") + "_pods_" + cmp.Or(podText, "all"),
		matches: func(p podIP, ns map[string]labels.Set) bool {
			nsLabels, found := ns[p.pod.Namespace]
			return found && nsSelector.Matches(nsLabels) && podSelector.Matches(labels.Set(p.pod.Labels))
		},
	}}
}

func selectIPBlock(block *networking.IPBlock) peerMatch {
	cidr, err := netip.ParsePrefix(block.CIDR)
	if err != nil || !cidr.Addr().Is4() {
		return peerMatch{}
	}
	cidr = cidr.Masked()
	except := make([]netip.Prefix, 0, len(block.Except))
	for _, entry := range block.Except {
		prefix, err := netip.ParsePrefix(entry)
		if err != nil || !prefix.Addr().Is4() || !cidr.Contains(prefix.Masked().Addr()) || prefix.Bits() <= cidr.Bits() {
			return peerMatch{}
		}
		except = append(except, prefix.Masked())
	}
	slices.SortFunc(except, netip.Prefix.Compare)
	except = slices.Compact(except)
	key := "cidr:" + cidr.String()
	for _, prefix := range except {
		key += "/" + prefix.String()
	}
	return peerMatch{kind: peerIPBlock, match: podMatch{
		key: key, hint: "cidr_" + cidr.String(),
		matches: func(p podIP, _ map[string]labels.Set) bool {
			return cidr.Contains(p.ip) && !slices.ContainsFunc(except, func(n netip.Prefix) bool { return n.Contains(p.ip) })
		},
	}, cidr: cidr, except: except}
}
