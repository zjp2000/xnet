package policy

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/containernetworking/plugins/pkg/ns"
	"golang.org/x/sys/unix"
	core "k8s.io/api/core/v1"
	networking "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes/fake"
	corelisters "k8s.io/client-go/listers/core/v1"
	ktesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"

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
	old.Spec.InitContainers = []core.Container{*old.Spec.Containers[0].DeepCopy()}
	for _, tc := range []struct {
		name string
		edit func(*core.Pod)
		want bool
	}{
		{"readiness", func(p *core.Pod) { p.Status.Conditions = []core.PodCondition{{Type: core.PodReady}} }, false},
		{"image", func(p *core.Pod) { p.Spec.Containers[0].Image = "other" }, false},
		{"annotation", func(p *core.Pod) { p.Annotations = map[string]string{"irrelevant": "true"} }, false},
		{"restart count", func(p *core.Pod) { p.Status.ContainerStatuses = []core.ContainerStatus{{RestartCount: 3}} }, false},
		{"UID", func(p *core.Pod) { p.UID = "new" }, true},
		{"node", func(p *core.Pod) { p.Spec.NodeName = "other" }, true},
		{"init port", func(p *core.Pod) { p.Spec.InitContainers[0].Ports[0].ContainerPort = 81 }, true},
		{"restartable init", func(p *core.Pod) {
			always := core.ContainerRestartPolicyAlways
			p.Spec.InitContainers[0].RestartPolicy = &always
		}, true},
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

type observingPodLister struct {
	corelisters.PodLister
	calls  int
	err    error
	onList func()
}

func (l *observingPodLister) List(selector labels.Selector) ([]*core.Pod, error) {
	l.calls++
	if l.onList != nil {
		l.onList()
	}
	if l.err != nil {
		return nil, l.err
	}
	return l.PodLister.List(selector)
}

func fakeNFT(t *testing.T, script string) {
	t.Helper()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "nft"), []byte("#!/bin/sh\n"+script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
}

func TestReconcileRetriesLatestCacheAndSkipsIdleWork(t *testing.T) {
	fakeNFT(t, `case "$1" in
    -s) echo "${NFT_DIGEST:-stateless table}";;
    -f) [ "$FAIL_NFT" = 0 ] && echo write >> "$NFT_WRITES" && cat >> "$NFT_WRITES";;
    *) exit 2;;
esac
`)
	writes := filepath.Join(t.TempDir(), "writes")
	t.Setenv("NFT_WRITES", writes)
	t.Setenv("FAIL_NFT", "0")
	c, _, _, policies := testController(t)
	lister := &observingPodLister{PodLister: c.podLister}
	c.podLister = lister
	c.nextAudit = time.Now().Add(policyAuditInterval)
	reconcile := func(changed bool, wantErr bool, calls int) {
		t.Helper()
		if err := c.reconcile(t.Context(), changed); (err != nil) != wantErr || c.dirty != wantErr || lister.calls != calls {
			t.Fatalf("reconcile(%v): err=%v dirty=%v lists=%d, want error=%v lists=%d", changed, err, c.dirty, lister.calls, wantErr, calls)
		}
	}
	reconcile(true, false, 1) // Forced startup even before the first audit.
	reconcile(false, false, 1)
	reconcile(true, false, 2) // Identical desired state makes no writes.
	initial, err := os.ReadFile(writes)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(initial), "write\n") != 1 || strings.Count(string(initial), "delete table") != 1 {
		t.Fatalf("expected one initialization, got %s", initial)
	}

	name, err := endpoint.RecordName("sandbox", endpoint.Endpoint{Namespace: "lab", Name: "web", UID: "uid"})
	if err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(c.dir, name+".json")
	if err := os.WriteFile(record, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	reconcile(true, true, 2)
	if err := os.Remove(record); err != nil {
		t.Fatal(err)
	}
	lister.err = errors.New("cache read failed")
	reconcile(false, true, 3)
	lister.err = nil
	policy := &networking.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: "lab", Name: "deny"}}
	addObjects(t, policies, policy)
	// An inactive policy does not produce a write; force a drift repair to test failure.
	c.nextAudit = time.Time{}
	t.Setenv("NFT_DIGEST", "drifted table")
	t.Setenv("FAIL_NFT", "1")
	reconcile(false, true, 4)
	if c.host.state.chains != nil {
		t.Fatal("failed table remained trusted")
	}

	// No new event is needed. Retry must read the cache again, not reuse the failed plan.
	if err := policies.Delete(policy); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAIL_NFT", "0")
	reconcile(false, false, 5)
	if len(c.host.state.chains) != 5 {
		t.Fatal("retry used deleted policy")
	}
	reconcile(false, false, 5)
	c.nextAudit = time.Time{}
	reconcile(false, false, 6)
	if !c.nextAudit.After(time.Now()) {
		t.Fatal("audit deadline was not advanced")
	}
	before, err := os.ReadFile(writes)
	if err != nil {
		t.Fatal(err)
	}
	c.nextAudit = time.Time{}
	t.Setenv("NFT_DIGEST", "modified table")
	reconcile(false, false, 7)
	after, err := os.ReadFile(writes)
	if err != nil {
		t.Fatal(err)
	}
	requireInScript(t, strings.TrimPrefix(string(after), string(before)), "delete table inet xnet_policy")
}

func writeRecord(t *testing.T, base string, ep endpoint.Endpoint) {
	t.Helper()
	data, err := json.Marshal(ep)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(base+".json", data, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestReconcileEndpointChangesAndNetNSFailure(t *testing.T) {
	fakeNFT(t, `case "$1" in
    -s) echo 'stateless table';;
    -f) exit 0;;
    *) exit 2;;
esac
`)
	c, _, _, _ := testController(t)
	lister := &observingPodLister{PodLister: c.podLister}
	c.podLister = lister
	if err := c.reconcile(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	// A regular file can pass the cheap stat identity check but cannot be opened as a netns.
	path := filepath.Join(t.TempDir(), "not-a-netns")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	var info unix.Stat_t
	if err := unix.Stat(path, &info); err != nil {
		t.Fatal(err)
	}
	ep := endpoint.Endpoint{Namespace: "lab", Name: "web", UID: "uid", IP: c.first, IfName: "eth0", NetNS: path, Device: info.Dev, Inode: info.Ino, Ticket: "ticket"}
	name, err := endpoint.RecordName("sandbox", ep)
	if err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(c.dir, name)
	writeRecord(t, base, ep)
	if err := c.reconcile(t.Context(), false); err == nil || !c.dirty || lister.calls != 1 {
		t.Fatalf("new endpoint must trigger reconciliation and failed OpenNS must leave dirty: %v", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := c.reconcile(t.Context(), false); err != nil || c.dirty || lister.calls != 2 {
		t.Fatalf("expected retry after netns disappears: %v", err)
	}

	// Simulate a previously applied registration whose netns is now gone, with its JSON still present.
	c.records = map[string]endpoint.Endpoint{base: ep}
	c.applied[base+":"+ep.Ticket] = c.host
	if err := c.reconcile(t.Context(), false); err != nil || len(c.records) != 0 || len(c.applied) != 0 || lister.calls != 3 {
		t.Fatalf("idle poll did not revoke stale endpoint: %v", err)
	}
	outside := ep
	outside.IP = netip.MustParseAddr("172.24.2.2")
	writeRecord(t, base, outside)
	if err := c.reconcile(t.Context(), true); err == nil || !strings.Contains(err.Error(), "outside this node's pool") || !c.dirty {
		t.Fatalf("out-of-pool endpoint must fail closed: %v", err)
	}
}

// Capture the registered handler so event filtering and coalescing can be tested synchronously.
type handlerInformer struct {
	cache.SharedIndexInformer
	handler cache.ResourceEventHandler
}

func (i *handlerInformer) AddEventHandler(handler cache.ResourceEventHandler) (cache.ResourceEventHandlerRegistration, error) {
	i.handler = handler
	return nil, nil
}

func TestEventsCoalesceWithoutLosingEventsDuringReconcile(t *testing.T) {
	fakeNFT(t, `case "$1" in
    -s) echo 'stateless table';;
    -f) exit 0;;
esac
`)
	c, _, _, _ := testController(t)
	wake := make(chan struct{}, 1)
	informer := &handlerInformer{}
	if _, err := watchChanges(informer, wake, podPolicyChanged); err != nil {
		t.Fatal(err)
	}
	old := safeTestPod("web", "local", "")
	unchanged := old.DeepCopy()
	unchanged.ResourceVersion = "2"
	informer.handler.OnUpdate(old, unchanged)
	if len(wake) != 0 {
		t.Fatal("irrelevant event triggered reconcile")
	}
	informer.handler.OnAdd(old, false)
	informer.handler.OnDelete(cache.DeletedFinalStateUnknown{})
	if len(wake) != 1 {
		t.Fatal("events were not coalesced")
	}
	<-wake
	lister := &observingPodLister{PodLister: c.podLister}
	c.podLister = lister
	lister.onList = func() {
		next := old.DeepCopy()
		next.Labels["role"] = "other"
		informer.handler.OnUpdate(old, next)
	}
	if err := c.reconcile(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	if len(wake) != 1 {
		t.Fatal("event during reconciliation was lost")
	}
	<-wake
	lister.onList = nil
	if err := c.reconcile(t.Context(), true); err != nil || lister.calls != 2 {
		t.Fatalf("queued event did not cause another snapshot: %v", err)
	}
}

func TestPolicyStopsOnContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client := fake.NewSimpleClientset()
	watching := make(chan struct{}, 3)
	client.PrependWatchReactor("*", func(ktesting.Action) (bool, watch.Interface, error) {
		select {
		case watching <- struct{}{}:
		default:
		}
		return false, nil, nil
	})
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, client, "local", make(chan subnet.Config), func() { t.Error("unexpected Ready") })
	}()
	timeout := time.After(5 * time.Second)
	for range 3 {
		select {
		case <-watching:
		case err := <-done:
			t.Fatalf("Run exited before cancellation: %v", err)
		case <-timeout:
			t.Fatal("informers did not start")
		}
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-timeout:
		t.Fatal("Run did not stop its informers")
	}
}

func TestAcknowledgementDoesNotRecreateDeletedOrReplacedRegistration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "endpoint")
	ep := endpoint.Endpoint{Ticket: "old"}
	for _, deleted := range []bool{true, false} {
		if !deleted {
			writeRecord(t, path, endpoint.Endpoint{Ticket: "replacement"})
		}
		if err := acknowledge(path, ep, "ok:old"); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(path + ".ready"); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("stale acknowledgement created: %v", err)
		}
	}
}

type testNetNS struct {
	ns.NetNS
	err  error
	onDo func() error
}

func (n testNetNS) Path() string { return "test-netns" }

func (n testNetNS) Do(run func(ns.NetNS) error) error {
	if n.onDo != nil {
		if err := n.onDo(); err != nil {
			return err
		}
	}
	if n.err != nil {
		return n.err
	}
	return run(n)
}

func TestReadyRequiresPodAndHostTransactions(t *testing.T) {
	// Never call the real nft from a unit test.
	fakeNFT(t, `case "$1" in
    -s) echo 'stateless table';;
    -f) if grep -q 'add chain inet xnet_policy host_in' && [ "$FAIL_HOST" = 1 ]; then exit 1; fi;;
    *) exit 2;;
esac
`)
	pod := policyPod("lab", "web", "10.0.0.2", true, 80)
	path := filepath.Join(t.TempDir(), "endpoint")
	records := map[string]endpoint.Endpoint{path: {Namespace: "lab", IP: pod.ip, IfName: "eth0", Ticket: "ticket"}}
	writeRecord(t, path, records[path])
	c := controller{pool: "10.0.0.2-10.0.0.5", applied: make(map[string]appliedTable)}
	s := &snapshot{pods: map[netip.Addr]podIP{pod.ip: pod}}
	compiled := compile(s)
	live := map[string]ns.NetNS{path: testNetNS{err: errors.New("pod write failed")}}
	wantNoAck := func() {
		t.Helper()
		if err := c.apply(t.Context(), s, compiled, records, live, false); err == nil {
			t.Fatal("expected an apply error")
		}
		if _, err := os.Stat(path + ".ready"); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("acknowledgement exists after apply error: %v", err)
		}
	}
	wantNoAck()
	live[path] = testNetNS{}
	delete(compiled.verdicts[egress].entries, pod.ip.String())
	wantNoAck() // Missing binding must not be treated as successful bypass.
	compiled = compile(s)
	t.Setenv("FAIL_HOST", "1")
	wantNoAck()
	t.Setenv("FAIL_HOST", "0")
	if c.applied[path+":ticket"].state.chains == nil {
		t.Fatal("successful Pod state lost after host failure")
	}
	if err := os.Mkdir(path+".ready", 0700); err != nil {
		t.Fatal(err)
	}
	if err := c.apply(t.Context(), s, compiled, records, live, false); err == nil || c.host.state.chains == nil {
		t.Fatalf("expected Ready write failure after successful rules: %v", err)
	}
	if err := os.Remove(path + ".ready"); err != nil {
		t.Fatal(err)
	}
	if err := c.apply(t.Context(), s, compiled, records, live, false); err != nil {
		t.Fatal(err)
	}
	ack, err := os.ReadFile(path + ".ready")
	if err != nil || string(ack) != "ok:ticket" {
		t.Fatalf("acknowledgement = %q, %v", ack, err)
	}

	ep := records[path]
	ep.Ticket = "replacement"
	records[path] = ep
	writeRecord(t, path, ep)
	s = &snapshot{}
	compiled = compile(s)
	if err := c.apply(t.Context(), s, compiled, records, live, false); err != nil {
		t.Fatal(err)
	}
	ack, err = os.ReadFile(path + ".ready")
	if err != nil || string(ack) != "ok:ticket" {
		t.Fatalf("pending registration must not receive new Ready: %q, %v", ack, err)
	}
	if _, ok := c.applied[path+":ticket"]; ok {
		t.Fatal("replacement inherited applied state")
	}
	isolated := c.applied[path+":replacement"].state
	for _, name := range chainName {
		if !strings.Contains(strings.Join(isolated.chains[name].rules, "\n"), "counter drop") {
			t.Fatalf("unapproved endpoint not isolated in %s", name)
		}
	}
	s.rejected = map[string]bool{path: true}
	if err := c.apply(t.Context(), s, compiled, records, live, false); err != nil {
		t.Fatal(err)
	}
	ack, err = os.ReadFile(path + ".ready")
	if err != nil || !strings.HasPrefix(string(ack), "reject:replacement\n") {
		t.Fatalf("expected rejection for new ticket: %q, %v", ack, err)
	}
}

func TestPartialPodApplyAndReadbackFailure(t *testing.T) {
	fakeNFT(t, `case "$1" in
    -s) [ ! -e "$FAIL_READBACK" ] && echo 'stateless table';;
    -f) echo write >> "$NFT_WRITES"; cat >> "$NFT_WRITES"
        if [ "$BREAK_READBACK" = 1 ]; then touch "$FAIL_READBACK"; fi;;
    *) exit 2;;
esac
`)
	dir := t.TempDir()
	writes, failReadback := filepath.Join(dir, "writes"), filepath.Join(dir, "fail-readback")
	t.Setenv("NFT_WRITES", writes)
	t.Setenv("FAIL_READBACK", failReadback)
	t.Setenv("BREAK_READBACK", "0")
	c := controller{pool: testPool, applied: make(map[string]appliedTable)}
	a, b := policyPod("lab", "web", "172.24.1.2", true, 80), policyPod("lab", "web", "172.24.1.3", true, 80)
	s := &snapshot{pods: map[netip.Addr]podIP{a.ip: a, b.ip: b}}
	records, live := make(map[string]endpoint.Endpoint), make(map[string]ns.NetNS)
	calls := 0
	for _, p := range []podIP{a, b} {
		path := filepath.Join(dir, p.ip.String())
		ep := endpointFor(p)
		ep.Ticket = "ticket"
		records[path] = ep
		writeRecord(t, path, ep)
		live[path] = testNetNS{onDo: func() error {
			calls++
			if calls == 2 {
				return errors.New("second Pod transaction failed")
			}
			return nil
		}}
	}
	if err := c.apply(t.Context(), s, compile(s), records, live, false); err == nil || len(c.applied) != 1 || c.host.state.chains != nil {
		t.Fatalf("expected partial Pod apply, got %v", err)
	}
	for path := range records {
		if _, err := os.Stat(path + ".ready"); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("early confirmation: %v", err)
		}
	}
	if err := c.apply(t.Context(), s, compile(s), records, live, false); err != nil || len(c.applied) != 2 {
		t.Fatalf("retry failed: %v", err)
	}
	log, err := os.ReadFile(writes)
	if err != nil || strings.Count(string(log), "write\n") != 3 {
		t.Fatalf("retry should reuse successful Pod state: %s, %v", log, err)
	}
	for path := range records {
		if ack, err := os.ReadFile(path + ".ready"); err != nil || string(ack) != "ok:ticket" {
			t.Fatalf("retry did not confirm %s: %s, %v", path, ack, err)
		}
	}

	// Write succeeds but readback fails: the applied cache must become untrusted.
	next := compile(&snapshot{}).hostRules(testPool)
	t.Setenv("BREAK_READBACK", "1")
	if err := c.host.sync(t.Context(), nil, next, false); err == nil || c.host.state.chains != nil {
		t.Fatalf("failed readback was cached: %v", err)
	}
	if err := os.Remove(failReadback); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BREAK_READBACK", "0")
	if err := c.host.sync(t.Context(), nil, next, false); err != nil || next.script(c.host.state) != "" {
		t.Fatalf("readback failure did not recover: %v", err)
	}
	log, err = os.ReadFile(writes)
	if err != nil || strings.Count(string(log), "delete table inet xnet_policy") != 4 {
		t.Fatalf("retry must rebuild untrusted table: %s, %v", log, err)
	}
	// Even a timeout during preflight/write must not leave a trusted applied state.
	expired, cancel := context.WithTimeout(t.Context(), 0)
	defer cancel()
	if err := c.host.sync(expired, nil, compile(s).hostRules(testPool), false); err == nil || c.host.state.chains != nil {
		t.Fatalf("timed out transaction was cached: %v", err)
	}
}
