package policy

import (
	"net/netip"
	"slices"
	"testing"

	networking "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
)

func TestPeerSelectorScope(t *testing.T) {
	pods := []podIP{
		policyPod("lab", "web", "172.24.1.2", true, 80),
		policyPod("lab", "worker", "172.24.2.2", false, 80),
		policyPod("trusted", "web", "172.24.2.3", false, 80),
		policyPod("trusted", "worker", "172.24.2.4", false, 80),
		policyPod("unknown", "web", "172.24.2.5", false, 80),
	}
	namespaces := map[string]labels.Set{"lab": {}, "trusted": {"trust": "yes"}}
	trusted := &metav1.LabelSelector{MatchLabels: map[string]string{"trust": "yes"}}
	for _, tc := range []struct {
		name string
		peer peerMatch
		kind peerKind
		want []int
	}{
		{"Any", anyPeer, peerAny, []int{0, 1, 2, 3, 4}},
		{"PodSelector", selectPeer(networking.NetworkPolicyPeer{PodSelector: roleSelector("web")}, "lab"), peerSelector, []int{0}},
		{"NamespaceSelector", selectPeer(networking.NetworkPolicyPeer{NamespaceSelector: trusted}, "lab"), peerSelector, []int{2, 3}},
		{"Combined", selectPeer(networking.NetworkPolicyPeer{NamespaceSelector: trusted, PodSelector: roleSelector("web")}, "lab"), peerSelector, []int{2}},
		{"EmptyNamespaceSelector", selectPeer(networking.NetworkPolicyPeer{NamespaceSelector: &metav1.LabelSelector{}}, "lab"), peerSelector, []int{0, 1, 2, 3}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.peer.kind != tc.kind {
				t.Fatalf("peer kind %d, want %d", tc.peer.kind, tc.kind)
			}
			for i, pod := range pods {
				if got := tc.peer.match.matches(pod, namespaces); got != slices.Contains(tc.want, i) {
					t.Errorf("pod %s: match = %v", pod.ip, got)
				}
			}
		})
	}
}

func TestPeerIPBlockAndStableKey(t *testing.T) {
	a := selectIPBlock(&networking.IPBlock{CIDR: "192.0.2.3/24", Except: []string{"192.0.2.128/26", "192.0.2.65/26", "192.0.2.71/26"}})
	b := selectIPBlock(&networking.IPBlock{CIDR: "192.0.2.0/24", Except: []string{"192.0.2.64/26", "192.0.2.128/26"}})
	if a.kind != peerIPBlock || b.kind != peerIPBlock || a.match.key != b.match.key || a.cidr != netip.MustParsePrefix("192.0.2.0/24") || !slices.Equal(a.except, b.except) || len(a.except) != 2 {
		t.Fatalf("equivalent prefixes did not normalize: %+v, %+v", a, b)
	}
	for ip, want := range map[string]bool{"192.0.2.15": true, "192.0.2.65": false, "192.0.2.130": false, "192.0.2.192": true, "192.0.3.15": false} {
		if got := a.match.matches(podIP{ip: netip.MustParseAddr(ip)}, nil); got != want {
			t.Errorf("%s: match %v, want %v", ip, got, want)
		}
	}
	selector := networking.NetworkPolicyPeer{PodSelector: roleSelector("web")}
	if selectPeer(selector, "lab").match.key == selectPeer(selector, "trusted").match.key {
		t.Fatal("scoped selectors in different namespaces share a key")
	}
}

func TestPeerInvalid(t *testing.T) {
	invalid := &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "role", Operator: "Invalid"}}}
	for _, peer := range []networking.NetworkPolicyPeer{
		{},
		{PodSelector: invalid},
		{NamespaceSelector: invalid},
		{IPBlock: &networking.IPBlock{CIDR: "192.0.2.0/24"}, PodSelector: roleSelector("web")},
		{IPBlock: &networking.IPBlock{CIDR: "invalid"}},
		{IPBlock: &networking.IPBlock{CIDR: "2001:db8::/64"}},
		{IPBlock: &networking.IPBlock{CIDR: "192.0.2.0/24", Except: []string{"192.0.3.0/25"}}},
		{IPBlock: &networking.IPBlock{CIDR: "192.0.2.0/24", Except: []string{"192.0.2.0/24"}}},
	} {
		if match := selectPeer(peer, "lab"); match.kind != peerInvalid || match.match.matches != nil {
			t.Errorf("invalid peer parsed as matchable: %+v", peer)
		}
	}
}
