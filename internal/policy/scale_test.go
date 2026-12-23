package policy

import (
	"fmt"
	"net/netip"
	"strings"
	"testing"

	networking "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/zjp2000/xnet/internal/policy/endpoint"
)

func scalePolicySnapshot(distribution string) *snapshot {
	s := &snapshot{pods: make(map[netip.Addr]podIP), namespaces: map[string]labels.Set{"lab": {}}, policies: make(map[string][]*networking.NetworkPolicy)}
	for i := range 100 {
		p := policyPod("lab", fmt.Sprintf("role-%d", i%10), fmt.Sprintf("172.24.1.%d", i+2), true, 8080)
		p.pod.Labels["local-target"] = "yes"
		for bit := range 7 {
			if i&(1<<bit) != 0 {
				p.pod.Labels[fmt.Sprintf("bit-%d", bit)] = "yes"
			}
		}
		s.pods[p.ip] = p
	}
	for i := range 100 {
		p := policyPod("lab", fmt.Sprintf("remote-%d", i), fmt.Sprintf("172.24.2.%d", i+2), false, 8080)
		s.pods[p.ip] = p
	}
	add := func(name string, target metav1.LabelSelector, peer string, port int32) {
		number := intstr.FromInt32(port)
		s.policies["lab"] = append(s.policies["lab"], &networking.NetworkPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "lab"},
			Spec: networking.NetworkPolicySpec{PodSelector: target, Ingress: []networking.NetworkPolicyIngressRule{{
				From: []networking.NetworkPolicyPeer{{PodSelector: roleSelector(peer)}}, Ports: []networking.NetworkPolicyPort{{Port: &number}},
			}}},
		})
	}
	switch distribution {
	case "shared":
		add("active", metav1.LabelSelector{MatchLabels: map[string]string{"local-target": "yes"}}, "frontend", 8080)
		for i := range 100 {
			add(fmt.Sprintf("inactive-%d", i), *roleSelector(fmt.Sprintf("remote-%d", i)), fmt.Sprintf("unique-%d", i), 9090)
		}
	case "ten":
		for i := range 10 {
			add(fmt.Sprintf("active-%d", i), *roleSelector(fmt.Sprintf("role-%d", i)), fmt.Sprintf("remote-%d", i), 8080)
		}
	case "overlap":
		add("base", metav1.LabelSelector{}, "frontend", 8080)
		for i := range 7 {
			add(fmt.Sprintf("bit-%d", i), metav1.LabelSelector{MatchLabels: map[string]string{fmt.Sprintf("bit-%d", i): "yes"}}, fmt.Sprintf("remote-%d", i), int32(8081+i))
		}
	}
	return s
}

func policyScaleState(s *snapshot) (nftState, nftState) {
	p := compile(s)
	ep := endpoint.Endpoint{IP: netip.MustParseAddr("172.24.1.65"), Namespace: "lab", IfName: "eth0"}
	return p.hostRules(testPool), p.podRules(testPool, ep, bindingFor(p, ep.IP))
}

func stateCounts(s nftState) string {
	var rules, sets, maps, mapElements int
	for _, c := range s.chains {
		rules += len(c.rules)
	}
	for _, set := range s.sets {
		if set.kind == "map" {
			maps++
			mapElements += len(set.elements.entries)
		} else {
			sets++
		}
	}
	return fmt.Sprintf("chains=%d rules=%d sets=%d maps=%d mapElements=%d", len(s.chains), rules, sets, maps, mapElements)
}

func TestScalePolicyCounts(t *testing.T) {
	for _, distribution := range []string{"shared", "ten", "overlap"} {
		s := scalePolicySnapshot(distribution)
		host, pod := policyScaleState(s)
		peer := policyPod("lab", "remote-0", "172.24.2.200", false, 8080)
		if distribution != "ten" {
			peer.pod.Labels["role"] = "frontend"
		}
		s.pods[peer.ip] = peer
		wantGroups, wantSets, wantPodSets := 1, 1, 1
		switch distribution {
		case "ten":
			wantGroups, wantSets = 10, 10
		case "overlap":
			wantGroups, wantSets, wantPodSets = 100, 8, 7
		}
		if len(host.chains) != 5+wantGroups || len(host.sets) != 2+wantSets || len(pod.chains) != 4 || len(pod.sets) != wantPodSets {
			t.Fatalf("%s unexpected object counts: host %s; pod %s", distribution, stateCounts(host), stateCounts(pod))
		}
		for _, dir := range dispatch {
			if len(host.sets[dir].elements.entries) != 100 {
				t.Fatalf("%s: expected exactly 100 local IP verdicts in %s", distribution, dir)
			}
		}
		checkReferences(t, host)
		checkReferences(t, pod)
		nextHost, nextPod := policyScaleState(s)
		diff, podDiff := nextHost.script(host), nextPod.script(pod)
		requireOnlySetChanges(t, diff)
		if strings.Count(diff, "\n") != 1 || podDiff != "" {
			t.Fatalf("%s unexpected peer-only update: %q; pod %q", distribution, diff, podDiff)
		}
		t.Logf("%s host %s; pod %s; remote update: host %q pod %q", distribution, stateCounts(host), stateCounts(pod), diff, podDiff)
	}
}

func BenchmarkScalePolicy(b *testing.B) {
	for _, distribution := range []string{"shared", "ten", "overlap"} {
		s := scalePolicySnapshot(distribution)
		ep := endpoint.Endpoint{IP: netip.MustParseAddr("172.24.1.65"), Namespace: "lab", IfName: "eth0"}
		first, second := compile(s), compile(s)
		host, pod := first.hostRules(testPool), first.podRules(testPool, ep, bindingFor(first, ep.IP))
		nextHost, nextPod := second.hostRules(testPool), second.podRules(testPool, ep, bindingFor(second, ep.IP))
		b.Run(distribution+"/compile", func(b *testing.B) {
			for b.Loop() {
				compile(s)
			}
		})
		b.Run(distribution+"/render", func(b *testing.B) {
			for b.Loop() {
				first.hostRules(testPool)
				first.podRules(testPool, ep, bindingFor(first, ep.IP))
			}
		})
		b.Run(distribution+"/script", func(b *testing.B) {
			for b.Loop() {
				if nextHost.script(host) != "" || nextPod.script(pod) != "" {
					b.Fatal("unexpected diff")
				}
			}
		})
	}
}

func nodePolicySnapshot(cluster, policies, local int) *snapshot {
	s := exampleSnapshot(cluster, policies, local)
	for namespace, policies := range s.policies {
		for _, p := range policies {
			p.Spec.Ingress[0].From[0].NamespaceSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"team": namespace}}
		}
	}
	return s
}

func BenchmarkFullNodePolicy(b *testing.B) {
	for _, size := range []struct {
		name                     string
		local, cluster, policies int
	}{
		{"small", 10, 100, 10},
		{"medium", 100, 1000, 25},
		{"large", 100, 5000, 25},
	} {
		s := nodePolicySnapshot(size.cluster, size.policies, size.local)
		b.Run(size.name, func(b *testing.B) { benchmarkNodeDiff(b, s, s, true) })
	}
}

func BenchmarkPolicyChanges(b *testing.B) {
	base := nodePolicySnapshot(1000, 25, 100)
	localIP := netip.MustParseAddr("172.24.1.3")
	remoteIP := netip.MustParseAddr("172.24.2.2")
	for _, change := range []struct {
		name string
		edit func(*snapshot)
	}{
		{"NoChange", nil},
		{"RemotePodLabelChange", func(s *snapshot) { s.pods[remoteIP].pod.Labels["role"] = "other" }},
		{"LocalPodLabelChange", func(s *snapshot) { s.pods[localIP].pod.Labels["role"] = "other" }},
		{"NamedPortChange", func(s *snapshot) { s.pods[localIP].pod.Spec.Containers[0].Ports[0].ContainerPort = 9090 }},
		{"PolicyRuleChange", func(s *snapshot) {
			s.policies["ns-0"][0].Spec.Ingress[0].Ports = []networking.NetworkPolicyPort{{Port: ptrPort(8080)}}
		}},
		{"LocalPodAdded", func(s *snapshot) {
			p := policyPod("ns-0", "role-0", "172.24.1.102", true, 8080)
			s.pods[p.ip] = p
		}},
		{"LocalPodRemoved", func(s *snapshot) { delete(s.pods, localIP) }},
	} {
		next := base
		if change.edit != nil {
			next = nodePolicySnapshot(1000, 25, 100)
			change.edit(next)
		}
		b.Run(change.name, func(b *testing.B) { benchmarkNodeDiff(b, base, next, change.edit == nil) })
	}
}

func benchmarkNodeDiff(b *testing.B, before, after *snapshot, unchanged bool) {
	previous := compile(before)
	host := previous.hostRules(testPool)
	pods := make(map[netip.Addr]nftState, len(previous.bindings))
	for ip, binding := range previous.bindings {
		pods[ip] = previous.podRules(testPool, endpointFor(before.pods[ip]), &binding)
	}
	var hostBytes, podBytes, changedPods int
	b.ReportAllocs()
	for b.Loop() {
		compiled := compile(after)
		hostBytes = len(compiled.hostRules(testPool).script(host))
		podBytes, changedPods = 0, 0
		// A removed endpoint has no remaining netns to update.
		for ip, binding := range compiled.bindings {
			diff := compiled.podRules(testPool, endpointFor(after.pods[ip]), &binding).script(pods[ip])
			if diff != "" {
				podBytes += len(diff)
				changedPods++
			}
		}
	}
	if unchanged != (hostBytes == 0 && podBytes == 0) {
		b.Fatalf("unexpected diff: host %d bytes, Pod %d bytes", hostBytes, podBytes)
	}
	b.ReportMetric(float64(hostBytes), "host-script-B/op")
	b.ReportMetric(float64(changedPods), "changed-pods/op")
	b.ReportMetric(float64(podBytes), "pod-script-B/op")
}
