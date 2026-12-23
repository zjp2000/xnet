package policy

import (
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

const replyRule = "ct direction reply ct state { established, related } return"

func groupFor(c *compiledPolicy, ip netip.Addr, dir direction) string {
	if group := c.bindings[ip][dir]; group != nil {
		return group.name
	}
	return ""
}

func bindingFor(c *compiledPolicy, ip netip.Addr) *podBinding {
	if binding, ok := c.bindings[ip]; ok {
		return &binding
	}
	return nil
}

func endpointFor(p podIP) endpoint.Endpoint {
	return endpoint.Endpoint{Namespace: p.pod.Namespace, IP: p.ip, IfName: "eth0"}
}

func checkReferences(t *testing.T, state nftState) {
	t.Helper()
	chains, sets := map[string]bool{}, map[string]bool{}
	for name, c := range state.chains {
		for _, rule := range c.rules {
			fields := strings.Fields(rule)
			for i, field := range fields {
				if field == "jump" || field == "goto" {
					chains[fields[i+1]] = true
				}
				if set, ok := strings.CutPrefix(field, "@"); ok {
					sets[set] = true
				}
			}
			if strings.HasPrefix(name, "ig_") || strings.HasPrefix(name, "eg_") {
				if slices.Contains(fields, "jump") || slices.Contains(fields, "accept") {
					t.Fatalf("group %s has invalid control flow: %s", name, rule)
				}
			}
		}
	}
	for name, set := range state.sets {
		if set.kind == "map" {
			for _, verdict := range set.elements.entries {
				if chain, ok := strings.CutPrefix(verdict, "goto "); ok {
					chains[chain] = true
				} else if verdict != "return" {
					t.Fatalf("invalid verdict %q", verdict)
				}
			}
		}
		if !sets[name] {
			t.Fatalf("unreferenced set/map %s", name)
		}
	}
	for name := range sets {
		if _, ok := state.sets[name]; !ok {
			t.Fatalf("undefined set/map %s", name)
		}
	}
	for name := range chains {
		if state.chains[name] == nil {
			t.Fatalf("undefined chain %s", name)
		}
	}
	for name, chain := range state.chains {
		if chain.hook == "" && !chains[name] {
			t.Fatalf("unreferenced chain %s", name)
		}
	}
}

func TestLocalPolicyGroupLifecycle(t *testing.T) {
	a := policyPod("lab", "backend", "172.24.1.2", true, 8080)
	b := policyPod("lab", "backend", "172.24.1.3", true, 8080)
	c := policyPod("lab", "backend", "172.24.1.4", true, 8080)
	c.pod.Labels["monitoring"] = "yes"
	d := policyPod("lab", "frontend", "172.24.1.5", true, 8080)
	remote := policyPod("lab", "remote-target", "172.24.2.2", false, 8080)
	monitor := policyPod("lab", "monitor", "172.24.2.3", false, 8080)
	policy := func(name string, selector metav1.LabelSelector, peer string, port int32) *networking.NetworkPolicy {
		number := intstr.FromInt32(port)
		return &networking.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: "lab", Name: name}, Spec: networking.NetworkPolicySpec{
			PodSelector: selector, Ingress: []networking.NetworkPolicyIngressRule{{
				From: []networking.NetworkPolicyPeer{{PodSelector: roleSelector(peer)}}, Ports: []networking.NetworkPolicyPort{{Port: &number}},
			}},
		}}
	}
	p := policy("p", *roleSelector("backend"), "frontend", 8080)
	q := policy("q", metav1.LabelSelector{MatchLabels: map[string]string{"monitoring": "yes"}}, "monitor", 9090)
	r := policy("r", *roleSelector("remote-target"), "unique-remote-peer", 7070)
	s := &snapshot{pods: make(map[netip.Addr]podIP), policies: map[string][]*networking.NetworkPolicy{"lab": {r, q, p}}}
	for _, pod := range []podIP{a, b, c, d, remote, monitor} {
		s.pods[pod.ip] = pod
	}
	locals := []podIP{a, b, c, d}
	var previousHost nftState
	var previousPods [4]nftState
	transition := func() (*compiledPolicy, string, [4]string) {
		t.Helper()
		compiled := compile(s)
		host := compiled.hostRules(testPool)
		checkReferences(t, host)
		var changes [4]string
		for i, pod := range locals {
			next := compiled.podRules(testPool, endpointFor(pod), bindingFor(compiled, pod.ip))
			checkReferences(t, next)
			changes[i] = next.script(previousPods[i])
			previousPods[i] = next
		}
		diff := host.script(previousHost)
		previousHost = host
		return compiled, diff, changes
	}
	compiled, _, _ := transition()
	pg, pqg := groupFor(compiled, a.ip, ingress), groupFor(compiled, c.ip, ingress)
	if len(compiled.groups) != 2 || len(compiled.sets) != 2 || pg == pqg || compiled.bindings[b.ip][ingress] != compiled.bindings[a.ip][ingress] || compiled.bindings[d.ip][ingress] != nil {
		t.Fatalf("unexpected groups: %v", compiled.bindings)
	}
	t.Logf("A/B: %s, C: %s, D: return; Egress: all return", pg, pqg)
	wantIngress := map[string]string{a.ip.String(): "goto " + pg, b.ip.String(): "goto " + pg, c.ip.String(): "goto " + pqg, d.ip.String(): "return"}
	wantEgress := map[string]string{a.ip.String(): "return", b.ip.String(): "return", c.ip.String(): "return", d.ip.String(): "return"}
	for dir, want := range [2]map[string]string{ingress: wantIngress, egress: wantEgress} {
		if got := previousHost.sets[dispatch[dir]].elements.entries; !maps.Equal(got, want) {
			t.Fatalf("unexpected map: %v, want %v", got, want)
		}
	}
	if !slices.Equal(previousHost.chains["incoming"].rules, []string{"ip daddr vmap @ingress_by_pod_ip", "counter drop"}) || !slices.Equal(previousHost.chains["outgoing"].rules, []string{"ip saddr vmap @egress_by_pod_ip", "counter drop"}) {
		t.Fatal("dispatch must drop unknown IPs")
	}
	var frontend, monitorSet string
	for name := range compiled.sets {
		if strings.Contains(name, "frontend") {
			frontend = name
		} else if strings.Contains(name, "monitor") {
			monitorSet = name
		}
	}
	allowP, allowQ := "ip saddr @"+frontend+" tcp dport 8080 return", "ip saddr @"+monitorSet+" tcp dport 9090 return"
	if frontend == "" || monitorSet == "" || !slices.Equal(previousHost.chains[pg].rules, []string{replyRule, allowP, "counter drop"}) || !slices.Equal(previousHost.chains[pqg].rules, []string{replyRule, allowP, allowQ, "counter drop"}) {
		t.Fatal("expected additive allows, not a cross-product of peers and ports")
	}
	for i, count := range []int{1, 1, 2, 0} {
		if len(previousPods[i].chains) != 4 || len(previousPods[i].sets) != count || !slices.Equal(previousPods[i].chains["outgoing"].rules, []string{"return"}) {
			t.Fatalf("unexpected Pod table %d: %s", i, stateCounts(previousPods[i]))
		}
	}
	if !slices.Equal(previousPods[3].chains["incoming"].rules, []string{"return"}) {
		t.Fatal("D should bypass ingress")
	}
	if !slices.Equal(previousPods[0].chains["incoming"].rules, previousHost.chains[pg].rules) || !slices.Equal(previousPods[2].chains["incoming"].rules, previousHost.chains[pqg].rules) {
		t.Fatal("Pod must render its own group directly")
	}

	// 1. Adding a remote frontend changes exactly one host Set element.
	peer := policyPod("lab", "frontend", "172.24.2.4", false, 8080)
	s.pods[peer.ip] = peer
	_, diff, podDiffs := transition()
	if want := "add element inet xnet_policy " + frontend + " { 172.24.2.4 }\n"; diff != want || podDiffs != [4]string{} {
		t.Fatalf("remote member update: %s, pod diffs %v", diff, podDiffs)
	}
	// 2. B joins an existing group, without changing any peer membership.
	b.pod = b.pod.DeepCopy()
	b.pod.Labels["monitoring"] = "yes"
	s.pods[b.ip] = b
	_, diff, podDiffs = transition()
	if want := "delete element inet xnet_policy ingress_by_pod_ip { 172.24.1.3 }\nadd element inet xnet_policy ingress_by_pod_ip { 172.24.1.3 : goto " + pqg + " }\n"; diff != want || podDiffs[0] != "" || podDiffs[1] == "" || podDiffs[2] != "" || podDiffs[3] != "" {
		t.Fatalf("target update: %s, pod diffs %v", diff, podDiffs)
	}
	t.Logf("B joins P+Q:\n%s", diff)
	// 3. A port change keeps group identity and does not rewrite either map.
	q = q.DeepCopy()
	q.Spec.Ingress[0].Ports[0].Port = ptrPort(9191)
	s.policies["lab"] = []*networking.NetworkPolicy{p, q, r}
	_, diff, podDiffs = transition()
	requireInScript(t, diff, "flush chain inet xnet_policy "+pqg, "tcp dport 9191 return")
	if strings.Contains(diff, "_by_pod_ip") || strings.Contains(diff, "flush chain inet xnet_policy "+pg) || strings.Contains(diff, " element ") || podDiffs[0] != "" || podDiffs[1] == "" || podDiffs[2] == "" || podDiffs[3] != "" {
		t.Fatalf("port update: %s, pod diffs %v", diff, podDiffs)
	}
	// 4. Removing Q frees the only P+Q group and its unshared set, in dependency order.
	s.policies["lab"] = []*networking.NetworkPolicy{p, r}
	compiled, diff, podDiffs = transition()
	requireOrdered(t, diff, "flush chain inet xnet_policy "+pqg, "delete element inet xnet_policy ingress_by_pod_ip { 172.24.1.3, 172.24.1.4 }", "add element inet xnet_policy ingress_by_pod_ip", "delete set inet xnet_policy "+monitorSet, "delete chain inet xnet_policy "+pqg)
	if len(compiled.groups) != 1 || len(compiled.sets) != 1 || podDiffs[0] != "" || podDiffs[3] != "" {
		t.Fatalf("Q deletion: %s, pod diffs %v", diff, podDiffs)
	}
	for _, diff := range podDiffs[1:3] {
		requireOrdered(t, diff, "flush chain inet xnet_policy incoming", "delete set inet xnet_policy "+monitorSet, "add rule inet xnet_policy incoming "+allowP)
	}
	// 5. Last policy goes away, but verified IPs retain explicit bypass.
	s.policies["lab"] = []*networking.NetworkPolicy{r}
	compiled, diff, podDiffs = transition()
	requireOrdered(t, diff, "flush chain inet xnet_policy "+pg, "delete element inet xnet_policy ingress_by_pod_ip", "add element inet xnet_policy ingress_by_pod_ip", "delete set inet xnet_policy "+frontend, "delete chain inet xnet_policy "+pg)
	if len(compiled.groups) != 0 || len(compiled.sets) != 0 || !maps.Equal(previousHost.sets[dispatch[ingress]].elements.entries, wantEgress) || !maps.Equal(previousHost.sets[dispatch[egress]].elements.entries, wantEgress) || podDiffs[3] != "" {
		t.Fatal("last active policy was not reclaimed")
	}
	_, diff, podDiffs = transition()
	if diff != "" || podDiffs != [4]string{} {
		t.Fatal("unchanged state produced writes")
	}
}

func ptrPort(n int32) *intstr.IntOrString {
	p := intstr.FromInt32(n)
	return &p
}

func requireOrdered(t *testing.T, script string, lines ...string) {
	t.Helper()
	for _, line := range lines {
		i := strings.Index(script, line)
		if i < 0 {
			t.Fatalf("expected ordered command %q in remaining script:\n%s", line, script)
		}
		script = script[i+len(line):]
	}
}

func TestFirstAndLastLocalTarget(t *testing.T) {
	p := policyPod("lab", "web", "172.24.1.2", true, 80)
	remote := policyPod("lab", "web", "172.24.2.2", false, 80)
	policy := &networking.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "lab"}, Spec: networking.NetworkPolicySpec{
		Ingress: []networking.NetworkPolicyIngressRule{{From: []networking.NetworkPolicyPeer{{PodSelector: roleSelector("peer")}}}},
	}}
	s := &snapshot{pods: map[netip.Addr]podIP{remote.ip: remote}, policies: map[string][]*networking.NetworkPolicy{"lab": {policy}}}
	before := compile(s).hostRules(testPool)
	if len(before.chains) != 5 || len(before.sets) != 2 || len(before.sets[dispatch[ingress]].elements.entries) != 0 {
		t.Fatal("remote-only namespace created policy objects")
	}
	s.pods[p.ip] = p
	compiled := compile(s)
	group := groupFor(compiled, p.ip, ingress)
	after := compiled.hostRules(testPool)
	requireOrdered(t, after.script(before), "add chain inet xnet_policy "+group, "add element inet xnet_policy ingress_by_pod_ip { 172.24.1.2 : goto "+group, "add set inet xnet_policy peer_", "add rule inet xnet_policy "+group)
	if len(compiled.sets) != 1 || len(compiled.groups[group].allow) != 1 || compiled.groups[group].allow[0] == "return" {
		t.Fatal("empty selector result is not an unrestricted rule")
	}
	delete(s.pods, p.ip)
	if script := compile(s).hostRules(testPool).script(after); !strings.Contains(script, "delete chain inet xnet_policy "+group) || !strings.Contains(script, "delete set inet xnet_policy peer_") {
		t.Fatalf("last local target not reclaimed: %s", script)
	}
}

func TestUnapprovedAndMissingBindingAreIsolated(t *testing.T) {
	p := policyPod("lab", "web", "172.24.1.2", true, 80)
	compiled := compile(&snapshot{pods: map[netip.Addr]podIP{p.ip: p}})
	for _, missing := range []bool{false, true} {
		var binding *podBinding
		if missing {
			delete(compiled.bindings, p.ip)
			binding = bindingFor(compiled, p.ip)
			host := compiled.hostRules(testPool)
			for _, name := range dispatch {
				if _, ok := host.sets[name].elements.entries[p.ip.String()]; ok {
					t.Fatal("missing binding must not have a host verdict")
				}
			}
		}
		state := compiled.podRules(testPool, endpointFor(p), binding)
		for _, name := range chainName {
			if !slices.Equal(state.chains[name].rules, []string{replyRule, "counter drop"}) || len(state.sets) != 0 {
				t.Fatal("missing or unapproved identity must remain isolated")
			}
		}
		if !slices.Equal(state.chains["pod_out"].rules, []string{`oifname "eth0" meta nfproto ipv6 drop`, `oifname "eth0" ip saddr != 172.24.1.2 counter drop`, `oifname "eth0" ip daddr ` + testPool + " jump outgoing"}) {
			t.Fatal("Pod hook or source guard changed")
		}
	}
}

func TestAllowExpressions(t *testing.T) {
	p := policyPod("lab", "web", "172.24.1.2", true, 80)
	tcp, udp, sctp, invalid := core.ProtocolTCP, core.ProtocolUDP, core.ProtocolSCTP, core.Protocol("invalid")
	end := int32(82)
	block := networking.NetworkPolicyPeer{IPBlock: &networking.IPBlock{CIDR: "192.0.2.1/24", Except: []string{"192.0.2.128/26", "192.0.2.64/26"}}}
	invalidPeer := networking.NetworkPolicyPeer{IPBlock: &networking.IPBlock{CIDR: "192.0.2.0/24", Except: []string{"192.0.3.0/24"}}}
	policy := &networking.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: "lab", Name: "rules"}, Spec: networking.NetworkPolicySpec{
		PolicyTypes: []networking.PolicyType{networking.PolicyTypeIngress}, Ingress: []networking.NetworkPolicyIngressRule{
			{From: []networking.NetworkPolicyPeer{block, invalidPeer}, Ports: []networking.NetworkPolicyPort{{Protocol: &udp}, {Protocol: &sctp, Port: ptrPort(80), EndPort: &end}}},
			{Ports: []networking.NetworkPolicyPort{{Protocol: &tcp, Port: ptrPort(443)}, {Protocol: &invalid}, {Port: ptrPort(0)}, {Port: ptrPort(90), EndPort: &end}}},
			{Ports: []networking.NetworkPolicyPort{{Port: ptrPort(443)}}},
			{From: []networking.NetworkPolicyPeer{{}, {IPBlock: &networking.IPBlock{CIDR: "invalid"}}}},
		},
		Egress: []networking.NetworkPolicyEgressRule{{}}, // explicit Ingress only
	}}
	s := &snapshot{pods: map[netip.Addr]podIP{p.ip: p}, policies: map[string][]*networking.NetworkPolicy{"lab": {policy}}}
	compiled := compile(s)
	group := compiled.groups[groupFor(compiled, p.ip, ingress)]
	prefix := "ip saddr 192.0.2.0/24 ip saddr != 192.0.2.64/26 ip saddr != 192.0.2.128/26 "
	if !slices.Equal(group.allow, []string{prefix + "meta l4proto udp return", prefix + "sctp dport 80-82 return", "tcp dport 443 return"}) || compiled.bindings[p.ip][egress] != nil || len(compiled.sets) != 0 {
		t.Fatalf("unexpected group rules: %v", group.allow)
	}
	// Rules and peer order cannot change the desired script or mutate informer objects.
	copy := policy.DeepCopy()
	slices.Reverse(copy.Spec.Ingress)
	slices.Reverse(copy.Spec.Ingress[3].Ports)
	slices.Reverse(copy.Spec.Ingress[3].From)
	s.policies["lab"] = []*networking.NetworkPolicy{copy}
	if diff := compile(s).hostRules(testPool).script(compiled.hostRules(testPool)); diff != "" {
		t.Fatalf("rule order changed state: %s", diff)
	}
	copy.Spec.Ingress = []networking.NetworkPolicyIngressRule{{}}
	compiled = compile(s)
	if !slices.Equal(compiled.groups[groupFor(compiled, p.ip, ingress)].allow, []string{"return"}) {
		t.Fatal("an empty rule should allow all")
	}
	copy.Spec.Ingress = nil
	compiled = compile(s)
	if group := compiled.groups[groupFor(compiled, p.ip, ingress)]; group == nil || len(group.allow) != 0 {
		t.Fatal("an empty rule list should isolate")
	}
}

func TestPeerUnionSharesSetsAcrossDirections(t *testing.T) {
	web := policyPod("lab", "web", "172.24.1.2", true, 80)
	local := policyPod("lab", "client", "172.24.1.3", true, 80)
	wrongNS := policyPod("wrong", "client", "172.24.2.2", false, 80)
	peer := policyPod("trusted", "other", "172.24.2.3", false, 80)
	peers := []networking.NetworkPolicyPeer{
		{PodSelector: roleSelector("client")},
		{NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"trust": "yes"}}},
	}
	policy := &networking.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: "allow", Namespace: "lab"}, Spec: networking.NetworkPolicySpec{
		PodSelector: *roleSelector("web"), Ingress: []networking.NetworkPolicyIngressRule{{From: peers}}, Egress: []networking.NetworkPolicyEgressRule{{To: peers}},
	}}
	second := policy.DeepCopy()
	second.Name = "also-allow"
	second.Spec.PolicyTypes = []networking.PolicyType{networking.PolicyTypeIngress}
	s := &snapshot{pods: map[netip.Addr]podIP{web.ip: web, local.ip: local, wrongNS.ip: wrongNS, peer.ip: peer},
		namespaces: map[string]labels.Set{"lab": {}, "wrong": {}, "trusted": {"trust": "yes"}}, policies: map[string][]*networking.NetworkPolicy{"lab": {second, policy}}}
	compiled := compile(s)
	if s.policies["lab"][0] != second {
		t.Fatal("compiler reordered the snapshot's policies in place")
	}
	in, out := compiled.groups[groupFor(compiled, web.ip, ingress)], compiled.groups[groupFor(compiled, web.ip, egress)]
	if len(compiled.sets) != 2 || len(in.allow) != 2 || len(out.allow) != 2 || !maps.Equal(in.sets, out.sets) {
		t.Fatal("distinct peers should union and share their sets across directions")
	}
	for name, set := range compiled.sets {
		want := local.ip.String()
		if strings.Contains(name, "ns_") {
			want = peer.ip.String()
		}
		if !maps.Equal(set.host.entries, map[string]string{want: ""}) {
			t.Fatalf("scope or union mismatch: %s %v", name, set.host.entries)
		}
	}
	copy := policy.DeepCopy()
	slices.Reverse(copy.Spec.Ingress[0].From)
	slices.Reverse(copy.Spec.Egress[0].To)
	s.policies["lab"] = []*networking.NetworkPolicy{copy, second}
	if diff := compile(s).hostRules(testPool).script(compiled.hostRules(testPool)); diff != "" {
		t.Fatalf("peer order changed state: %s", diff)
	}
}

func TestNamedPortDestinationTuples(t *testing.T) {
	a := policyPod("lab", "web", "172.24.1.2", true, 8080)
	b := policyPod("lab", "web", "172.24.1.3", true, 9090)
	remote := policyPod("lab", "web", "172.24.2.2", false, 7070)
	excluded := policyPod("lab", "web", "172.24.2.130", false, 6060)
	client := policyPod("lab", "client", "172.24.1.4", true, 80)
	missing := policyPod("lab", "web", "172.24.2.3", false, 0)
	name := intstr.FromString("http")
	ports := []networking.NetworkPolicyPort{{Port: &name}}
	policy := &networking.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "lab"}, Spec: networking.NetworkPolicySpec{
		PodSelector: *roleSelector("web"), Ingress: []networking.NetworkPolicyIngressRule{{Ports: ports}},
	}}
	egressPolicy := &networking.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: "client", Namespace: "lab"}, Spec: networking.NetworkPolicySpec{
		PodSelector: *roleSelector("client"), PolicyTypes: []networking.PolicyType{networking.PolicyTypeEgress}, Egress: []networking.NetworkPolicyEgressRule{
			{Ports: ports}, {Ports: ports, To: []networking.NetworkPolicyPeer{{IPBlock: &networking.IPBlock{CIDR: "172.24.2.0/24", Except: []string{"172.24.2.128/25"}}}}},
		},
	}}
	s := &snapshot{pods: make(map[netip.Addr]podIP), policies: map[string][]*networking.NetworkPolicy{"lab": {policy, egressPolicy}}}
	for _, pod := range []podIP{a, b, remote, excluded, client, missing} {
		s.pods[pod.ip] = pod
	}
	compiled := compile(s)
	if groupFor(compiled, a.ip, ingress) != groupFor(compiled, b.ip, ingress) || len(compiled.sets) != 3 {
		t.Fatal("named-port target fragments should be shared")
	}
	localTuples := map[string]string{"172.24.1.2 . tcp . 8080": "", "172.24.1.3 . tcp . 9090": ""}
	for name, set := range compiled.sets {
		var host, local map[string]string
		switch {
		case strings.HasPrefix(name, "target_port_"):
			host, local = localTuples, localTuples
		case strings.HasPrefix(name, "peer_port_any_"):
			host, local = maps.Clone(localTuples), maps.Clone(localTuples)
			host["172.24.2.2 . tcp . 7070"], host["172.24.2.130 . tcp . 6060"] = "", ""
			host["172.24.1.4 . tcp . 80"], local["172.24.1.4 . tcp . 80"] = "", ""
		case strings.HasPrefix(name, "peer_port_cidr_"):
			host, local = map[string]string{"172.24.2.2 . tcp . 7070": ""}, nil
		default:
			t.Fatalf("unexpected set %s", name)
		}
		if !maps.Equal(set.host.entries, host) || !maps.Equal(set.local.entries, local) {
			t.Fatalf("unexpected tuples in %s: host %v local %v", name, set.host.entries, set.local.entries)
		}
	}
	// No cross-product between destination IPs and their named port numbers.
	for _, pod := range []podIP{a, b} {
		state := compiled.podRules(testPool, endpointFor(pod), bindingFor(compiled, pod.ip))
		if len(state.sets) != 1 {
			t.Fatal("backend should reference only its ingress tuple set")
		}
		for _, set := range state.sets {
			if set.typ != "ipv4_addr . inet_proto . inet_service" || !maps.Equal(set.elements.entries, localTuples) {
				t.Fatalf("unexpected local tuple set: %+v", set)
			}
		}
	}
}
