package policy

import (
	"net/netip"
	"slices"
	"testing"

	core "k8s.io/api/core/v1"
	networking "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/intstr"
)

func TestSelectorAndIPBlockRules(t *testing.T) {
	app := func(ns, role string) *core.Pod {
		return &core.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Labels: map[string]string{"role": role}}}
	}
	number, end := intstr.FromInt32(80), int32(82)
	s := snapshot{
		namespaces: map[string]labels.Set{"blue": {"team": "blue"}, "green": {"team": "green"}},
		pods: []podIP{{app("blue", "client"), netip.MustParseAddr("172.24.1.2")},
			{app("blue", "other"), netip.MustParseAddr("172.24.1.3")}, {app("green", "client"), netip.MustParseAddr("172.24.2.2")}},
		policies: map[string][]*networking.NetworkPolicy{"main": {{Spec: networking.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{"role": "server"}},
			Ingress: []networking.NetworkPolicyIngressRule{{
				From: []networking.NetworkPolicyPeer{{
					NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"team": "blue"}},
					PodSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{"role": "client"}},
				}},
				Ports: []networking.NetworkPolicyPort{{Port: &number, EndPort: &end}},
			}},
			Egress: []networking.NetworkPolicyEgressRule{{To: []networking.NetworkPolicyPeer{{IPBlock: &networking.IPBlock{
				CIDR: "192.0.2.3/24", Except: []string{"192.0.2.128/25"},
			}}}}},
		}}}},
	}
	got := s.rules(app("main", "server"))
	if !slices.Equal(got.ingress, []string{"ip saddr { 172.24.1.2 } tcp dport 80-82 "}) ||
		!slices.Equal(got.egress, []string{"ip daddr 192.0.2.0/24 ip daddr != 192.0.2.128/25 "}) {
		t.Fatalf("unexpected ACL: %+v", got)
	}
	if other := s.rules(app("main", "server")); !slices.Equal(other.ingress, got.ingress) || !slices.Equal(other.egress, got.egress) || len(s.peers) != 2 {
		t.Fatalf("second server must reuse both peer matches; acl=%+v cached=%d", other, len(s.peers))
	}
	if got := s.rules(app("main", "client")); got.ingress != nil || got.egress != nil {
		t.Fatalf("unselected Pod should not be isolated: %+v", got)
	}
}

func TestRejectRawNetworkCapabilities(t *testing.T) {
	pod := &core.Pod{Spec: core.PodSpec{Containers: []core.Container{{Name: "app"}}}}
	if safePod(pod) {
		t.Fatal("Pod with runtime default capabilities must not start")
	}
	caps := &core.Capabilities{Drop: []core.Capability{"ALL"}, Add: []core.Capability{"NET_BIND_SERVICE"}}
	pod.Spec.Containers[0].SecurityContext = &core.SecurityContext{Capabilities: caps}
	if !safePod(pod) {
		t.Fatal("drop ALL with NET_BIND_SERVICE should be allowed")
	}
	for _, bad := range []core.Capability{"NET_ADMIN", "NET_RAW", "SYS_ADMIN"} {
		caps.Add = []core.Capability{bad}
		if safePod(pod) {
			t.Fatalf("Pod was allowed to add %s", bad)
		}
	}
}
