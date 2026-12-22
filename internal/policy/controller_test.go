package policy

import (
	"context"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/containernetworking/plugins/pkg/ns"
	core "k8s.io/api/core/v1"
	networking "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/zjp2000/xnet/internal/policy/endpoint"
	"github.com/zjp2000/xnet/internal/subnet"
)

func TestPolicyDoesNotSignalReadyOnStartupFailure(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	config := make(chan subnet.Config, 1)
	config <- subnet.Config{PodCIDR: "not a CIDR"}
	err := Run(ctx, fake.NewSimpleClientset(), "node", config, func() { t.Error("policy must not signal readiness") })
	if err == nil || !strings.Contains(err.Error(), "initialize NetworkPolicy") {
		t.Fatalf("expected initialization failure, got %v", err)
	}
}

func TestPodPolicyChanged(t *testing.T) {
	old := &core.Pod{Spec: core.PodSpec{Containers: []core.Container{{
		SecurityContext: &core.SecurityContext{Capabilities: &core.Capabilities{Drop: []core.Capability{"ALL"}}},
		Ports:           []core.ContainerPort{{Name: "http", ContainerPort: 80}},
	}}}}
	for _, tc := range []struct {
		name string
		edit func(*core.Pod)
		want bool
	}{
		{"readiness", func(p *core.Pod) { p.Status.Conditions = []core.PodCondition{{Type: core.PodReady}} }, false},
		{"image", func(p *core.Pod) { p.Spec.Containers[0].Image = "other" }, false},
		{"IP", func(p *core.Pod) { p.Status.PodIP = "10.0.0.5" }, true},
		{"labels", func(p *core.Pod) { p.Labels = map[string]string{"app": "web"} }, true},
		{"terminal", func(p *core.Pod) { p.Status.Phase = core.PodSucceeded }, true},
		{"named port", func(p *core.Pod) { p.Spec.Containers[0].Ports[0].ContainerPort = 8080 }, true},
		{"unsafe ephemeral container", func(p *core.Pod) { p.Spec.EphemeralContainers = []core.EphemeralContainer{{}} }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next := old.DeepCopy()
			tc.edit(next)
			if got := podPolicyChanged(old, next); got != tc.want {
				t.Fatalf("podPolicyChanged = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRulesetKeepsEventsOnReadFailureAndRetriesWrites(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "nft"), []byte(`#!/bin/sh
case "$1" in
    -s) echo 'stateless table';;
    -f) [ "$FAIL_NFT" = 0 ];;
    *) exit 2;;
esac
`), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	c := ruleset{dir: t.TempDir(), pool: testPool, nextAudit: time.Now().Add(policyAuditInterval)}
	pending := &pendingChanges{wake: make(chan struct{}, 1)}
	name, err := endpoint.RecordName("sandbox", endpoint.Endpoint{Namespace: "lab", Name: "web", UID: "uid"})
	if err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(c.dir, name+".json")
	if err := os.WriteFile(record, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	pending.record(eventKey{namespaceEvent, "lab"}, &core.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "lab"}})
	if err := c.reconcile(t.Context(), pending); err == nil || pending.empty() {
		t.Fatalf("read failure must keep event pending: %v", err)
	}
	if err := os.Remove(record); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAIL_NFT", "1")
	if err := c.reconcile(t.Context(), pending); err == nil || !c.dirty || !pending.empty() || c.index.namespaces["lab"] == nil {
		t.Fatalf("write failure must preserve the updated desired state for retry: %v", err)
	}
	t.Setenv("FAIL_NFT", "0")
	if err := c.reconcile(t.Context(), pending); err != nil || c.dirty || c.host.state.chains == nil {
		t.Fatalf("expected retry without another event: %v", err)
	}
}

func TestInputTracksIPConflictsAndVerifiedEndpoints(t *testing.T) {
	c := ruleset{
		node: "local", cluster: netip.MustParsePrefix("172.24.0.0/16"), local: netip.MustParsePrefix("172.24.1.0/24"),
		pods: make(map[string]*core.Pod), remote: make(map[netip.Addr]map[string]*core.Pod),
		policies: make(map[string]map[string]*networking.NetworkPolicy), rejected: make(map[string]bool),
	}
	update := func(events map[eventKey]any, records map[string]endpoint.Endpoint) {
		t.Helper()
		c.updateInput(events, records)
		c.records = records
	}
	pod := func(name, node, ip string) *core.Pod {
		p := policyPod("lab", "web", ip, node == "local", 80).pod
		p.Name, p.UID, p.Spec.NodeName, p.Status.PodIP = name, "uid", node, ip
		p.Spec.Containers[0].SecurityContext = &core.SecurityContext{Capabilities: &core.Capabilities{Drop: []core.Capability{"ALL"}}}
		return p
	}
	local := pod("local", "local", "172.24.1.2")
	a, b := pod("a", "other", "172.24.2.2"), pod("b", "other", "172.24.2.2")
	ep := endpoint.Endpoint{Namespace: "lab", Name: "local", UID: "uid", IP: netip.MustParseAddr(local.Status.PodIP)}
	remote := netip.MustParseAddr(a.Status.PodIP)
	localKey, bKey, nsKey := eventKey{podEvent, "lab/local"}, eventKey{podEvent, "lab/b"}, eventKey{namespaceEvent, "lab"}
	update(map[eventKey]any{nsKey: &core.Namespace{}, localKey: local, {podEvent, "lab/a"}: a, bKey: b}, nil)
	if len(c.index.pods) != 0 {
		t.Fatal("Pod Add must not approve local IP without an endpoint or a conflicting remote IP")
	}
	records := map[string]endpoint.Endpoint{"endpoint": ep}
	update(map[eventKey]any{bKey: nil}, records)
	if !c.index.pods[ep.IP].local || c.index.pods[remote].pod != a {
		t.Fatal("expected the live endpoint and surviving remote Pod to become eligible")
	}
	update(nil, map[string]endpoint.Endpoint{"endpoint": ep, "duplicate": ep})
	if c.index.pods[ep.IP].pod != nil {
		t.Fatal("conflicting local endpoints must not be approved")
	}
	update(nil, records)
	before := c.index.hostRules(testPool)
	update(map[eventKey]any{nsKey: nil}, records)
	script := c.index.hostRules(testPool).script(before)
	requireInScript(t, script, "delete element inet xnet_policy ingress_by_pod_ip { 172.24.1.2 }")
	if c.index.pods[ep.IP].pod != nil || c.index.pods[remote].pod != a {
		t.Fatal("namespace deletion should revoke the local endpoint without removing the remote Pod")
	}
	update(map[eventKey]any{nsKey: &core.Namespace{}}, records)
	if !c.index.pods[ep.IP].local {
		t.Fatal("namespace add should re-evaluate the registered local endpoint")
	}
	update(nil, nil)
	if c.index.pods[ep.IP].pod != nil {
		t.Fatal("endpoint removal must revoke the IP without a Kubernetes event")
	}
	moved := a.DeepCopy()
	moved.Status.PodIP = "172.24.3.2"
	update(map[eventKey]any{{podEvent, "lab/a"}: moved}, nil)
	if c.index.pods[remote].pod != nil || c.index.pods[netip.MustParseAddr(moved.Status.PodIP)].pod != moved {
		t.Fatal("Pod IP update must remove the old IP and add the new IP")
	}
}

type testNetNS struct {
	ns.NetNS
	err error
}

func (n testNetNS) Do(run func(ns.NetNS) error) error {
	if n.err != nil {
		return n.err
	}
	return run(n)
}

func TestReadyRequiresPodAndHostTransactions(t *testing.T) {
	// Never call the real nft from a unit test.
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "nft"), []byte(`#!/bin/sh
case "$1" in
    -s) echo 'stateless table';;
    -f) if grep -q 'add chain inet xnet_policy host_in' && [ "$FAIL_HOST" = 1 ]; then exit 1; fi;;
    *) exit 2;;
esac
`), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	pod := policyPod("lab", "web", "10.0.0.2", true, 80)
	path := filepath.Join(t.TempDir(), "endpoint")
	records := map[string]endpoint.Endpoint{path: {Namespace: "lab", IP: pod.ip, IfName: "eth0", Ticket: "ticket"}}
	c := ruleset{pool: "10.0.0.2-10.0.0.5", applied: make(map[string]appliedTable)}
	c.index.update(map[netip.Addr]podIP{pod.ip: pod}, nil, nil)
	live := map[string]ns.NetNS{path: testNetNS{err: errors.New("pod write failed")}}
	wantNoAck := func() {
		t.Helper()
		if err := c.apply(t.Context(), records, live, false); err == nil {
			t.Fatal("expected an apply error")
		}
		if _, err := os.Stat(path + ".ready"); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("acknowledgement exists after apply error: %v", err)
		}
	}
	wantNoAck()
	live[path] = testNetNS{}
	t.Setenv("FAIL_HOST", "1")
	wantNoAck()
	t.Setenv("FAIL_HOST", "0")
	if err := c.apply(t.Context(), records, live, false); err != nil {
		t.Fatal(err)
	}
	ack, err := os.ReadFile(path + ".ready")
	if err != nil || string(ack) != "ok:ticket" {
		t.Fatalf("acknowledgement = %q, %v", ack, err)
	}
}
