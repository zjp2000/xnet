package policy

import (
	"maps"
	"net/netip"
	"slices"
	"testing"

	networking "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
)

func TestCompileWithoutPolicies(t *testing.T) {
	local := policyPod("lab", "web", "172.24.1.2", true, 80)
	remote := policyPod("lab", "web", "172.24.2.2", false, 80)
	compiled := compile(&snapshot{pods: map[netip.Addr]podIP{local.ip: local, remote.ip: remote}})
	if got, ok := compiled.bindings[local.ip]; !ok || got != (podBinding{}) || len(compiled.bindings) != 1 || len(compiled.groups) != 0 || len(compiled.sets) != 0 {
		t.Fatalf("expected only an empty local binding, got %+v", compiled)
	}
}

func TestCompileDirectionsAndEmptyRules(t *testing.T) {
	p := policyPod("lab", "web", "172.24.1.2", true, 80)
	for _, tc := range []struct {
		name            string
		types           []networking.PolicyType
		ingress, egress []string // nil = unisolated, empty = default deny
	}{
		{"IngressOnly", []networking.PolicyType{networking.PolicyTypeIngress}, []string{}, nil},
		{"EgressOnly", []networking.PolicyType{networking.PolicyTypeEgress}, nil, []string{}},
		{"Both", []networking.PolicyType{networking.PolicyTypeEgress, networking.PolicyTypeIngress}, []string{}, []string{}},
		{"Default", nil, []string{}, nil},
		{"DefaultWithEgressRules", nil, []string{}, []string{"return"}},
		{"AllowAll", []networking.PolicyType{networking.PolicyTypeIngress}, []string{"return"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy := &networking.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: "lab", Name: "policy"},
				Spec: networking.NetworkPolicySpec{PolicyTypes: tc.types}}
			if len(tc.ingress) > 0 {
				policy.Spec.Ingress = []networking.NetworkPolicyIngressRule{{}}
			}
			if len(tc.egress) > 0 {
				policy.Spec.Egress = []networking.NetworkPolicyEgressRule{{}}
			}
			s := &snapshot{pods: map[netip.Addr]podIP{p.ip: p}, policies: map[string][]*networking.NetworkPolicy{"lab": {policy}}}
			binding, ok := compile(s).bindings[p.ip]
			if !ok {
				t.Fatal("missing local binding")
			}
			for dir, want := range [2][]string{ingress: tc.ingress, egress: tc.egress} {
				group := binding[dir]
				if (group == nil) != (want == nil) || group != nil && !slices.Equal(group.allow, want) {
					t.Fatalf("direction %d: group = %+v, want %v", dir, group, want)
				}
			}
		})
	}
}

func TestCompileInvalidTargetSelector(t *testing.T) {
	pod := policyPod("main", "web", "172.24.1.2", true, 8080)
	other := policyPod("main", "other", "172.24.1.3", true, 8080)
	unaffected := policyPod("other", "web", "172.24.1.4", true, 8080)
	policies := []*networking.NetworkPolicy{
		{ObjectMeta: metav1.ObjectMeta{Name: "allow", Namespace: "main"}, Spec: networking.NetworkPolicySpec{
			Ingress: []networking.NetworkPolicyIngressRule{{From: []networking.NetworkPolicyPeer{{PodSelector: roleSelector("web")}}}},
		}},
		{ObjectMeta: metav1.ObjectMeta{Name: "invalid", Namespace: "main"}, Spec: networking.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "role", Operator: "Invalid"}}},
		}},
	}
	index := compile(&snapshot{pods: map[netip.Addr]podIP{pod.ip: pod, other.ip: other, unaffected.ip: unaffected}, policies: map[string][]*networking.NetworkPolicy{"main": policies}})
	if len(index.sets) != 0 || len(index.groups) != 2 {
		t.Fatal("unused sets from invalid policy program must not survive")
	}
	for _, dir := range []direction{ingress, egress} {
		group := index.bindings[pod.ip][dir]
		if group == nil || len(group.allow) != 0 || index.bindings[other.ip][dir] != group || index.bindings[unaffected.ip][dir] != nil {
			t.Fatalf("direction %d: expected namespace-local isolation without allows", dir)
		}
	}
}

func TestCompileStableOrdering(t *testing.T) {
	s := exampleSnapshot(100, 10, 250)
	first := compile(s)
	wantHost := first.hostRules(testPool)
	for range 10 {
		// Reinsert all resources in reverse order, including the policies in each namespace.
		other := &snapshot{pods: make(map[netip.Addr]podIP), namespaces: make(map[string]labels.Set), policies: make(map[string][]*networking.NetworkPolicy)}
		for _, ip := range slices.Backward(slices.SortedFunc(maps.Keys(s.pods), netip.Addr.Compare)) {
			other.pods[ip] = s.pods[ip]
		}
		for _, namespace := range slices.Backward(slices.Sorted(maps.Keys(s.namespaces))) {
			other.namespaces[namespace] = s.namespaces[namespace]
			policies := slices.Clone(s.policies[namespace])
			slices.Reverse(policies)
			other.policies[namespace] = policies
		}
		second := compile(other)
		if diff := second.hostRules(testPool).script(wantHost); diff != "" {
			t.Fatalf("unexpected host diff: %s", diff)
		}
		for _, pod := range s.pods {
			if !pod.local {
				continue
			}
			ep := endpointFor(pod)
			if diff := second.podRules(testPool, ep, bindingFor(second, ep.IP)).script(first.podRules(testPool, ep, bindingFor(first, ep.IP))); diff != "" {
				t.Fatalf("unexpected pod diff: %s", diff)
			}
		}
	}
}
