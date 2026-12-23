package policy

import (
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"testing"

	core "k8s.io/api/core/v1"
	networking "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/zjp2000/xnet/internal/policy/endpoint"
)

const testPool = "172.24.1.2-172.24.1.254"

func policyPod(ns, role, ip string, local bool, port int32) podIP {
	return podIP{ip: netip.MustParseAddr(ip), local: local, pod: &core.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Labels: map[string]string{"role": role}},
		Spec: core.PodSpec{Containers: []core.Container{{Ports: []core.ContainerPort{{
			Name: "http", ContainerPort: port,
		}}}}},
	}}
}

func roleSelector(value string) *metav1.LabelSelector {
	return &metav1.LabelSelector{MatchLabels: map[string]string{"role": value}}
}

func requireInScript(t *testing.T, script string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if !strings.Contains(script, part) {
			t.Fatalf("script missing %q:\n%s", part, script)
		}
	}
}

func requireOnlySetChanges(t *testing.T, script string) {
	t.Helper()
	for line := range strings.Lines(script) {
		if !(strings.HasPrefix(line, "add element ") || strings.HasPrefix(line, "delete element ")) || strings.Contains(line, "_by_pod_ip") {
			t.Fatalf("unexpected change %q in:\n%s", line, script)
		}
	}
}

func TestSelectorSetNamesKeepDistinctKeys(t *testing.T) {
	sets := make(policySets)
	program := &namespaceRules{sets: make(map[string]string)}
	value := strings.Repeat("a", 60)
	a := localMatch("team-a", labels.SelectorFromSet(labels.Set{"app.kubernetes.io/name": value + ".a"}))
	b := localMatch("team-a", labels.SelectorFromSet(labels.Set{"app.kubernetes.io/name": value + "_a"}))
	first := sets.useSet(program, "target", a, "", "")
	second := sets.useSet(program, "target", b, "", "")
	const prefix = "target_team-a_app_kubernetes_io_name_"
	requireInScript(t, first, prefix)
	requireInScript(t, second, prefix)
	if first == second || sets.useSet(program, "target", a, "", "") != first || len(first) != len("target_")+48+1+32 {
		t.Fatalf("expected bounded, stable names that preserve distinct selector keys; got %q and %q", first, second)
	}
}

func TestLabelChangesOnlyUpdateAffectedSets(t *testing.T) {
	server := policyPod("main", "other", "172.24.1.2", true, 8080)
	client := policyPod("blue", "client", "172.24.1.3", true, 8080)
	wrongRole := policyPod("blue", "other", "172.24.1.4", true, 8080)
	remote := policyPod("green", "client", "172.24.2.2", false, 8080)
	pods := map[netip.Addr]podIP{server.ip: server, client.ip: client, wrongRole.ip: wrongRole, remote.ip: remote}
	namespaces := map[string]labels.Set{"main": {}, "blue": {"team": "blue"}, "green": {"team": "green"}}
	number, end := intstr.FromInt32(80), int32(82)
	policies := []*networking.NetworkPolicy{{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "main"}, Spec: networking.NetworkPolicySpec{
		PodSelector: *roleSelector("server"),
		Ingress: []networking.NetworkPolicyIngressRule{{
			From: []networking.NetworkPolicyPeer{{
				NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"team": "blue"}},
				PodSelector:       roleSelector("client"),
			}},
			Ports: []networking.NetworkPolicyPort{{Port: &number, EndPort: &end}},
		}},
		Egress: []networking.NetworkPolicyEgressRule{{To: []networking.NetworkPolicyPeer{{IPBlock: &networking.IPBlock{
			CIDR: "192.0.2.3/24", Except: []string{"192.0.2.128/25"},
		}}}}},
	}}}
	s := &snapshot{pods: pods, namespaces: namespaces, policies: map[string][]*networking.NetworkPolicy{"main": policies}}
	index := compile(s)
	program := index.programs["main"]
	ep := endpoint.Endpoint{Namespace: "main", IP: server.ip, IfName: "eth0"}
	host, pod := index.hostRules(testPool), index.podRules(testPool, ep, true)
	initial := host.script(nftState{})
	requireInScript(t, initial, "ip daddr vmap @ingress_by_pod_ip", "ip saddr vmap @egress_by_pod_ip",
		"172.24.1.2 : goto incoming_main,", "172.24.1.2 : goto outgoing_main,", "172.24.1.3 : return", "tcp dport 80-82 return",
		"ip daddr != @isolated_ingress_main return", "ip saddr != @isolated_egress_main return",
		"ip daddr @target_main_role_server_", "ip saddr @peer_ns_team_blue_pods_role_client_",
		"ip daddr 192.0.2.0/24 ip daddr != 192.0.2.128/25 return", "{ 172.24.1.3 }")
	if strings.Contains(initial, "172.24.2.2") || strings.Contains(initial, "{ 172.24.1.4 }") {
		t.Fatalf("peer set must match both selectors:\n%s", initial)
	}

	server.pod = server.pod.DeepCopy()
	server.pod.Labels["role"] = "server"
	pods[server.ip] = server
	index = compile(s)
	nextHost, nextPod := index.hostRules(testPool), index.podRules(testPool, ep, true)
	for _, script := range []string{nextHost.script(host), nextPod.script(pod)} {
		requireOnlySetChanges(t, script)
		requireInScript(t, script, program.isolated[ingress]+" { 172.24.1.2 }", program.isolated[egress]+" { 172.24.1.2 }", "add element inet xnet_policy target_")
	}
	namespaces["blue"] = labels.Set{"team": "other"}
	namespaces["green"] = labels.Set{"team": "blue"}
	index = compile(s)
	for _, tc := range []struct {
		script string
		remote bool
	}{{index.hostRules(testPool).script(nextHost), true}, {index.podRules(testPool, ep, true).script(nextPod), false}} {
		requireOnlySetChanges(t, tc.script)
		requireInScript(t, tc.script, "delete element inet xnet_policy peer_", "{ 172.24.1.3 }")
		if strings.Contains(tc.script, "172.24.2.2") != tc.remote || strings.Contains(tc.script, "isolated_") {
			t.Fatalf("namespace label change must only update relevant peer elements:\n%s", tc.script)
		}
	}
}

func TestNamedPortTuplesAndIsolationUnion(t *testing.T) {
	client := policyPod("main", "client", "172.24.1.2", true, 8080)
	localWeb := policyPod("main", "web", "172.24.1.3", true, 8080)
	remoteWeb := policyPod("main", "web", "172.24.2.2", false, 9090)
	pods := map[netip.Addr]podIP{client.ip: client, localWeb.ip: localWeb, remoteWeb.ip: remoteWeb}
	port := intstr.FromString("http")
	policies := []*networking.NetworkPolicy{
		{ObjectMeta: metav1.ObjectMeta{Name: "deny", Namespace: "main"}, Spec: networking.NetworkPolicySpec{PolicyTypes: []networking.PolicyType{networking.PolicyTypeEgress}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "main"}, Spec: networking.NetworkPolicySpec{
			PodSelector: *roleSelector("client"),
			Ingress:     []networking.NetworkPolicyIngressRule{{Ports: []networking.NetworkPolicyPort{{Port: &port}}}},
			Egress:      []networking.NetworkPolicyEgressRule{{Ports: []networking.NetworkPolicyPort{{Port: &port}}, To: []networking.NetworkPolicyPeer{{PodSelector: roleSelector("web")}}}},
		}},
	}
	s := &snapshot{pods: pods, policies: map[string][]*networking.NetworkPolicy{"main": policies}}
	index := compile(s)
	before := index.hostRules(testPool)
	initial := before.script(nftState{})
	requireInScript(t, initial, "ip daddr . meta l4proto . th dport @target_port_main_role_client_tcp_http_",
		"ip daddr . meta l4proto . th dport @peer_port_main_role_web_tcp_http_",
		"{ 172.24.1.2 . tcp . 8080 }", "{ 172.24.1.3 . tcp . 8080, 172.24.2.2 . tcp . 9090 }")
	client.pod = client.pod.DeepCopy()
	client.pod.Labels["role"] = "other"
	pods[client.ip] = client
	index = compile(s)
	script := index.hostRules(testPool).script(before)
	requireOnlySetChanges(t, script)
	requireInScript(t, script, "delete element inet xnet_policy target_port_", index.programs["main"].isolated[ingress]+" { 172.24.1.2 }")
	if strings.Contains(script, index.programs["main"].isolated[egress]) {
		t.Fatalf("remaining policy must continue to isolate egress:\n%s", script)
	}
}

func TestVerdictMapUpdatesWhenPodIPIsReused(t *testing.T) {
	pod := policyPod("old", "web", "172.24.1.2", true, 8080)
	policies := []*networking.NetworkPolicy{{ObjectMeta: metav1.ObjectMeta{Name: "deny", Namespace: "new-ns"}}}
	s := &snapshot{pods: map[netip.Addr]podIP{pod.ip: pod}, policies: map[string][]*networking.NetworkPolicy{"new-ns": policies}}
	index := compile(s)
	before := index.hostRules(testPool)
	pod.pod = pod.pod.DeepCopy()
	pod.pod.Namespace = "new-ns"
	s.pods[pod.ip] = pod
	index = compile(s)
	script := index.hostRules(testPool).script(before)
	requireInScript(t, script, "delete element inet xnet_policy ingress_by_pod_ip { 172.24.1.2 }\nadd element inet xnet_policy ingress_by_pod_ip { 172.24.1.2 : goto incoming_new-ns }")
	if strings.Contains(script, "egress_by_pod_ip") || strings.Contains(script, "add table") {
		t.Fatalf("must update only the affected map/set:\n%s", script)
	}
}

func TestPolicyChangesOnlyUpdateAffectedNFTObjects(t *testing.T) {
	a := policyPod("a", "web", "172.24.1.2", true, 80)
	b := policyPod("b", "web", "172.24.1.3", true, 80)
	policy := func(namespace string) *networking.NetworkPolicy {
		return &networking.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "allow"},
			Spec: networking.NetworkPolicySpec{Ingress: []networking.NetworkPolicyIngressRule{{
				From: []networking.NetworkPolicyPeer{{NamespaceSelector: &metav1.LabelSelector{}}},
			}}}}
	}
	forA, forB := policy("a"), policy("b")
	s := &snapshot{
		pods:       map[netip.Addr]podIP{a.ip: a, b.ip: b},
		namespaces: map[string]labels.Set{"a": {}, "b": {}},
		policies:   map[string][]*networking.NetworkPolicy{"a": {forA}, "b": {forB}},
	}
	index := compile(s)
	unaffected := index.programs["b"]
	var peer string
	for name := range unaffected.sets {
		if strings.HasPrefix(name, "peer_") {
			peer = name
		}
	}
	if index.sets[peer] == nil || index.programs["a"].sets[peer] == "" {
		t.Fatal("expected a peer set shared across both namespaces")
	}

	before := index.hostRules(testPool)
	forA = forA.DeepCopy()
	forA.Spec.PodSelector = *roleSelector("other")
	s.policies["a"] = []*networking.NetworkPolicy{forA}
	index = compile(s)
	after := index.hostRules(testPool)
	script := after.script(before)
	requireInScript(t, script, "delete element inet xnet_policy "+index.programs["a"].isolated[ingress]+" { 172.24.1.2 }")
	if strings.Contains(script, "_by_pod_ip") || strings.Contains(script, "incoming_b") ||
		strings.Contains(script, " set inet xnet_policy "+peer) || strings.Contains(script, " element inet xnet_policy "+peer) {
		t.Fatalf("policy update touched an unrelated program, map or shared set:\n%s", script)
	}
	delete(s.policies, "a")
	index = compile(s)
	remaining := index.hostRules(testPool)
	script = remaining.script(after)
	requireInScript(t, script, "add element inet xnet_policy ingress_by_pod_ip { 172.24.1.2 : return }", "delete chain inet xnet_policy incoming_a")
	if strings.Contains(script, peer) || strings.Contains(script, "172.24.1.3") || index.sets[peer] == nil {
		t.Fatalf("deleting policy must retain shared state and unrelated map entries:\n%s", script)
	}
	delete(s.policies, "b")
	index = compile(s)
	requireInScript(t, index.hostRules(testPool).script(remaining), "delete set inet xnet_policy "+peer)
	if index.sets[peer] != nil || len(index.programs) != 0 {
		t.Fatal("deleting the final policy must remove the unused sets and programs")
	}
}

func TestInvalidTargetSelectorDiscardsAllows(t *testing.T) {
	pod := policyPod("main", "web", "172.24.1.2", true, 8080)
	policies := []*networking.NetworkPolicy{
		{ObjectMeta: metav1.ObjectMeta{Name: "allow", Namespace: "main"}, Spec: networking.NetworkPolicySpec{
			Ingress: []networking.NetworkPolicyIngressRule{{}},
		}},
		{ObjectMeta: metav1.ObjectMeta{Name: "invalid", Namespace: "main"}, Spec: networking.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "role", Operator: "Invalid"}}},
		}},
	}
	index := compile(&snapshot{pods: map[netip.Addr]podIP{pod.ip: pod}, policies: map[string][]*networking.NetworkPolicy{"main": policies}})
	if len(index.sets) != 2 {
		t.Fatal("unused sets from invalid policy program must not survive")
	}
	program := index.programs["main"]
	for _, dir := range []direction{ingress, egress} {
		set := index.sets[program.isolated[dir]]
		if len(program.allow[dir]) != 0 || set == nil {
			t.Fatalf("direction %d: expected isolation without allows", dir)
		}
		if _, ok := set.host.entriesOrEmpty()[pod.ip.String()]; !ok {
			t.Fatalf("direction %d: expected the Pod in the isolation set", dir)
		}
	}
}

func TestCompileIsIdempotent(t *testing.T) {
	s := exampleSnapshot(100, 10)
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
			ep := endpoint.Endpoint{Namespace: pod.pod.Namespace, IP: pod.ip, IfName: "eth0"}
			if diff := second.podRules(testPool, ep, true).script(first.podRules(testPool, ep, true)); diff != "" {
				t.Fatalf("unexpected pod diff: %s", diff)
			}
		}
	}
}

func TestNamedPortsIncludeRestartableInitOnly(t *testing.T) {
	pod := policyPod("main", "web", "172.24.1.2", true, 80).pod
	always := core.ContainerRestartPolicyAlways
	pod.Spec.InitContainers = []core.Container{
		{Ports: []core.ContainerPort{{Name: "http", ContainerPort: 81}}},
		{RestartPolicy: &always, Ports: []core.ContainerPort{{Name: "http", ContainerPort: 82}, {Name: "http", ContainerPort: 83, Protocol: core.ProtocolUDP}}},
	}
	if got := namedPorts(pod, "http", core.ProtocolTCP); !slices.Equal(got, []int32{80, 82}) {
		t.Fatalf("TCP named ports = %v", got)
	}
	if got := namedPorts(pod, "http", core.ProtocolUDP); !slices.Equal(got, []int32{83}) {
		t.Fatalf("UDP named ports = %v", got)
	}
}

func exampleSnapshot(pods, policies int) *snapshot {
	s := &snapshot{pods: make(map[netip.Addr]podIP, pods), namespaces: make(map[string]labels.Set), policies: make(map[string][]*networking.NetworkPolicy)}
	for i := range pods {
		namespace := fmt.Sprintf("ns-%d", i%5)
		ip := fmt.Sprintf("172.24.%d.%d", 1+i/250, 2+i%250)
		pod := policyPod(namespace, fmt.Sprintf("role-%d", i%policies), ip, i < 250, 8080)
		s.pods[pod.ip] = pod
		s.namespaces[namespace] = labels.Set{"team": namespace}
	}
	for i := range policies {
		namespace := fmt.Sprintf("ns-%d", i%5)
		port := intstr.FromString("http")
		s.policies[namespace] = append(s.policies[namespace], &networking.NetworkPolicy{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: fmt.Sprintf("policy-%d", i)},
			Spec: networking.NetworkPolicySpec{
				PodSelector: *roleSelector(fmt.Sprintf("role-%d", i)),
				Ingress:     []networking.NetworkPolicyIngressRule{{From: []networking.NetworkPolicyPeer{{NamespaceSelector: &metav1.LabelSelector{}}}}},
				Egress:      []networking.NetworkPolicyEgressRule{{To: []networking.NetworkPolicyPeer{{NamespaceSelector: &metav1.LabelSelector{}, PodSelector: roleSelector(fmt.Sprintf("role-%d", (i+1)%policies))}}, Ports: []networking.NetworkPolicyPort{{Port: &port}}}},
			},
		})
	}
	return s
}

func BenchmarkCompilePolicy(b *testing.B) {
	for _, size := range [][2]int{{100, 10}, {1000, 50}, {5000, 100}} {
		s := exampleSnapshot(size[0], size[1])
		b.Run(fmt.Sprintf("%dPods-%dPolicies", size[0], size[1]), func(b *testing.B) {
			for b.Loop() {
				compile(s)
			}
		})
	}
}

func BenchmarkPolicyReconcileDiff(b *testing.B) {
	for _, size := range [][2]int{{100, 10}, {1000, 50}, {5000, 100}} {
		s := exampleSnapshot(size[0], size[1])
		ep := endpoint.Endpoint{Namespace: "ns-0", IP: netip.MustParseAddr("172.24.1.2"), IfName: "eth0"}
		first, second := compile(s), compile(s)
		beforeHost, afterHost := first.hostRules(testPool), second.hostRules(testPool)
		beforePod, afterPod := first.podRules(testPool, ep, true), second.podRules(testPool, ep, true)
		b.Run(fmt.Sprintf("%dPods-%dPolicies", size[0], size[1]), func(b *testing.B) {
			for b.Loop() {
				if afterHost.script(beforeHost) != "" || afterPod.script(beforePod) != "" {
					b.Fatal("unexpected diff")
				}
			}
		})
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
