package policy

import (
	"net/netip"
	"strings"
	"testing"

	core "k8s.io/api/core/v1"
	networking "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	corelisters "k8s.io/client-go/listers/core/v1"
	networkinglisters "k8s.io/client-go/listers/networking/v1"
	"k8s.io/client-go/tools/cache"

	"github.com/zjp2000/xnet/internal/policy/endpoint"
)

func testController(t *testing.T) (*controller, cache.Indexer, cache.Indexer, cache.Indexer) {
	t.Helper()
	pods := cache.NewIndexer(cache.MetaNamespaceKeyFunc, nil)
	namespaces := cache.NewIndexer(cache.MetaNamespaceKeyFunc, nil)
	policies := cache.NewIndexer(cache.MetaNamespaceKeyFunc, nil)
	return &controller{
		dir: t.TempDir(), node: "local", pool: testPool,
		cluster: netip.MustParsePrefix("172.24.0.0/16"), local: netip.MustParsePrefix("172.24.1.0/24"),
		first: netip.MustParseAddr("172.24.1.2"), last: netip.MustParseAddr("172.24.1.254"),
		podLister: corelisters.NewPodLister(pods), namespaceLister: corelisters.NewNamespaceLister(namespaces),
		policyLister: networkinglisters.NewNetworkPolicyLister(policies),
		applied:      make(map[string]appliedTable),
	}, pods, namespaces, policies
}

func safeTestPod(name, node, ip string) *core.Pod {
	p := policyPod("lab", "web", "172.24.1.2", node == "local", 80).pod
	p.Name, p.UID, p.Spec.NodeName, p.Status.PodIP = name, "uid", node, ip
	p.Spec.Containers[0].SecurityContext = &core.SecurityContext{Capabilities: &core.Capabilities{Drop: []core.Capability{"ALL"}}}
	return p
}

func mustSnapshot(t *testing.T, c *controller, records map[string]endpoint.Endpoint) *snapshot {
	t.Helper()
	s, err := c.buildSnapshot(records)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func addObjects(t *testing.T, index cache.Indexer, objects ...any) {
	t.Helper()
	for _, obj := range objects {
		if err := index.Add(obj); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSnapshotLocalIdentity(t *testing.T) {
	for _, tc := range []struct {
		name                                     string
		edit                                     func(*core.Pod, *endpoint.Endpoint)
		missingNS, duplicate, approved, rejected bool
	}{
		{name: "valid", approved: true},
		{name: "no status IP", edit: func(p *core.Pod, _ *endpoint.Endpoint) { p.Status.PodIP = "" }, approved: true},
		{name: "terminal local", edit: func(p *core.Pod, _ *endpoint.Endpoint) { p.Status.Phase = core.PodFailed }, approved: true},
		{name: "UID mismatch", edit: func(_ *core.Pod, e *endpoint.Endpoint) { e.UID = "old" }},
		{name: "name mismatch", edit: func(_ *core.Pod, e *endpoint.Endpoint) { e.Name = "old" }},
		{name: "namespace mismatch", edit: func(_ *core.Pod, e *endpoint.Endpoint) { e.Namespace = "other" }},
		{name: "node mismatch", edit: func(p *core.Pod, _ *endpoint.Endpoint) { p.Spec.NodeName = "other" }},
		{name: "missing namespace", missingNS: true},
		{name: "duplicate IP", duplicate: true},
		{name: "host network", edit: func(p *core.Pod, _ *endpoint.Endpoint) { p.Spec.HostNetwork = true }, rejected: true},
		{name: "unsafe", edit: func(p *core.Pod, _ *endpoint.Endpoint) { p.Spec.Containers[0].SecurityContext = nil }, rejected: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, pods, namespaces, _ := testController(t)
			p := safeTestPod("web", "local", "172.24.1.2")
			ep := endpoint.Endpoint{Namespace: p.Namespace, Name: p.Name, UID: string(p.UID), IP: netip.MustParseAddr(p.Status.PodIP)}
			if tc.edit != nil {
				tc.edit(p, &ep)
			}
			addObjects(t, pods, p)
			if !tc.missingNS {
				addObjects(t, namespaces, &core.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "lab"}})
			}
			records := map[string]endpoint.Endpoint{"endpoint": ep}
			if tc.duplicate {
				duplicate := p.DeepCopy()
				duplicate.Name, duplicate.UID = "duplicate", "different"
				addObjects(t, pods, duplicate)
				ep2 := ep
				ep2.Name, ep2.UID = duplicate.Name, string(duplicate.UID)
				records["duplicate"] = ep2
			}
			s := mustSnapshot(t, c, records)
			if (s.namespaces["lab"] == nil) != tc.missingNS || s.pods[ep.IP].local != tc.approved || s.rejected["endpoint"] != tc.rejected {
				t.Fatalf("unexpected snapshot: %+v", s)
			}
			if got := compile(s).verdicts[ingress].entries[ep.IP.String()]; (got == "return") != tc.approved {
				t.Fatalf("unexpected ingress verdict %q", got)
			}
		})
	}
}

func TestSnapshotRemoteIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, ip string
		edit     func(*core.Pod)
		want     bool
	}{
		{name: "valid", ip: "172.24.2.2", want: true},
		{name: "empty IP"},
		{name: "invalid IP", ip: "invalid"},
		{name: "outside cluster", ip: "10.0.0.1"},
		{name: "local CIDR", ip: "172.24.1.2"},
		{name: "IPv6", ip: "fd00::1"},
		{name: "unscheduled", ip: "172.24.2.2", edit: func(p *core.Pod) { p.Spec.NodeName = "" }},
		{name: "local without endpoint", ip: "172.24.1.2", edit: func(p *core.Pod) { p.Spec.NodeName = "local" }},
		{name: "terminal", ip: "172.24.2.2", edit: func(p *core.Pod) { p.Status.Phase = core.PodSucceeded }},
		{name: "host network", ip: "172.24.2.2", edit: func(p *core.Pod) { p.Spec.HostNetwork = true }},
		{name: "unsafe", ip: "172.24.2.2", edit: func(p *core.Pod) { p.Spec.Containers[0].SecurityContext = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, pods, _, _ := testController(t)
			p := safeTestPod("remote", "other", tc.ip)
			if tc.edit != nil {
				tc.edit(p)
			}
			addObjects(t, pods, p)
			s := mustSnapshot(t, c, nil)
			if (len(s.pods) == 1) != tc.want {
				t.Fatalf("unexpected Pod identities: %v", s.pods)
			}
		})
	}
}

func TestSnapshotRebuildsCurrentIdentitiesAndPolicies(t *testing.T) {
	c, pods, namespaces, policies := testController(t)
	local := safeTestPod("local", "local", "")
	a, b := safeTestPod("a", "other", "172.24.2.2"), safeTestPod("b", "other", "172.24.2.2")
	namespace := &core.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "lab"}}
	policy := &networking.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: "lab", Name: "deny"}}
	addObjects(t, pods, local, a, b)
	addObjects(t, namespaces, namespace)
	addObjects(t, policies, policy)
	ep := endpoint.Endpoint{Namespace: "lab", Name: "local", UID: "uid", IP: netip.MustParseAddr("172.24.1.2")}
	remote := netip.MustParseAddr(a.Status.PodIP)
	records := map[string]endpoint.Endpoint{"endpoint": ep}
	s := mustSnapshot(t, c, records)
	if !s.pods[ep.IP].local || s.pods[remote].pod != nil {
		t.Fatal("only the registered local identity may be approved")
	}
	if err := pods.Delete(b); err != nil {
		t.Fatal(err)
	}
	s = mustSnapshot(t, c, records)
	if s.pods[remote].pod != a {
		t.Fatal("remote conflict did not recover")
	}
	before := compile(s).hostRules(testPool)
	oldGroup := strings.TrimPrefix(before.sets[dispatch[ingress]].elements.entries[ep.IP.String()], "goto ")
	if err := namespaces.Delete(namespace); err != nil {
		t.Fatal(err)
	}
	s = mustSnapshot(t, c, records)
	if s.pods[ep.IP].pod != nil || s.pods[remote].pod != a || s.namespaces["lab"] != nil {
		t.Fatal("namespace deletion must revoke the local identity and namespace labels")
	}
	match := selectPeer(networking.NetworkPolicyPeer{NamespaceSelector: &metav1.LabelSelector{}}, "lab", "ip saddr")
	if match.matches(s.pods[remote], s.namespaces) {
		t.Fatal("deleted namespace matched an empty selector")
	}
	requireInScript(t, compile(s).hostRules(testPool).script(before), "delete element inet xnet_policy ingress_by_pod_ip { 172.24.1.2 }")
	addObjects(t, namespaces, namespace)
	if !mustSnapshot(t, c, records).pods[ep.IP].local {
		t.Fatal("namespace recreation did not restore approval")
	}
	if err := pods.Delete(local); err != nil {
		t.Fatal(err)
	}
	if mustSnapshot(t, c, records).pods[ep.IP].pod != nil {
		t.Fatal("deleted Pod still approved")
	}
	newPod := local.DeepCopy()
	newPod.UID = "replacement"
	addObjects(t, pods, newPod)
	if mustSnapshot(t, c, records).pods[ep.IP].pod != nil {
		t.Fatal("replacement inherited old ticket approval")
	}
	ep.UID = "replacement"
	ep.Ticket = "replacement-ticket"
	records["endpoint"] = ep
	if mustSnapshot(t, c, records).pods[ep.IP].pod != newPod {
		t.Fatal("new endpoint was not approved")
	}
	if mustSnapshot(t, c, nil).pods[ep.IP].pod != nil {
		t.Fatal("removed endpoint was still approved")
	}
	moved := a.DeepCopy()
	moved.Status.PodIP = "172.24.3.2"
	addObjects(t, pods, moved)
	if err := policies.Delete(policy); err != nil {
		t.Fatal(err)
	}
	s = mustSnapshot(t, c, records)
	if s.pods[remote].pod != nil || s.pods[netip.MustParseAddr(moved.Status.PodIP)].pod != moved || len(s.policies) != 0 {
		t.Fatal("snapshot retained old PodIP or deleted policy")
	}
	requireInScript(t, compile(s).hostRules(testPool).script(before), "delete chain inet xnet_policy "+oldGroup, "add element inet xnet_policy ingress_by_pod_ip { 172.24.1.2 : return }")
}
