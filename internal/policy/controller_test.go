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
	core "k8s.io/api/core/v1"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"github.com/zjp2000/xnet/internal/policy/endpoint"
	"github.com/zjp2000/xnet/internal/subnet"
)

type countingManager struct {
	ctrl.Manager
	added int
}

func (m *countingManager) Add(r manager.Runnable) error {
	m.added++
	return m.Manager.Add(r)
}

func TestSetupRegistersOnePolicyController(t *testing.T) {
	mgr, err := ctrl.NewManager(&rest.Config{Host: "http://127.0.0.1"}, ctrl.Options{
		Controller: config.Controller{SkipNameValidation: new(true)},
	})
	if err != nil {
		t.Fatal(err)
	}
	counting := &countingManager{Manager: mgr}
	if _, err := SetupWithManager(counting, "node", nil, nil); err != nil {
		t.Fatal(err)
	}
	if counting.added != 1 {
		t.Fatalf("registered %d policy controllers, want 1", counting.added)
	}
}

func TestPolicyControllerDoesNotSignalReadyOnStartupFailure(t *testing.T) {
	ctx, fail := context.WithCancelCause(t.Context())
	defer fail(nil)
	c := policyController{fail: fail, onReady: func() { t.Error("policy must not signal readiness") }}
	if result, err := c.Reconcile(ctx, ctrl.Request{}); err != nil || result != (ctrl.Result{}) || ctx.Err() != nil {
		t.Fatalf("before activation: result=%v error=%v ctx=%v", result, err, ctx.Err())
	}
	c.config.Store(&subnet.Config{PodCIDR: "not a CIDR"})
	result, err := c.Reconcile(ctx, ctrl.Request{})
	if cause := context.Cause(ctx); err != nil || result != (ctrl.Result{}) || cause == nil || !strings.Contains(cause.Error(), "initialize NetworkPolicy") {
		t.Fatalf("after failure: result=%v error=%v cause=%v", result, err, cause)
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

type listCounter struct {
	client.Reader
	lists int
	err   error
}

func (r *listCounter) List(context.Context, client.ObjectList, ...client.ListOption) error {
	r.lists++
	return r.err
}

func TestRulesetSkipsIdlePollAndRetries(t *testing.T) {
	reader := &listCounter{}
	pool := "10.0.0.2-10.0.0.5"
	c := ruleset{client: reader, dir: t.TempDir(), pool: pool, host: appliedTable{state: (&policyIndex{}).hostRules(pool)},
		nextAudit: time.Now().Add(policyAuditInterval), first: netip.MustParseAddr("10.0.0.2"), last: netip.MustParseAddr("10.0.0.5")}
	reconcile := func(revision uint64, wantLists int) {
		t.Helper()
		reader.lists = 0
		if err := c.reconcile(t.Context(), revision); !errors.Is(err, reader.err) || reader.lists != wantLists {
			t.Fatalf("reconcile(%d): err=%v, lists=%d; want err=%v, lists=%d", revision, err, reader.lists, reader.err, wantLists)
		}
	}
	reconcile(0, 3) // startup
	reconcile(0, 0)
	reconcile(1, 3) // API change

	// The registry is unchanged, but the previously live netns is gone.
	path := filepath.Join(c.dir, "record")
	ep := endpoint.Endpoint{Namespace: "ns", Name: "pod", UID: "uid", NetNS: filepath.Join(c.dir, "missing"),
		IfName: "eth0", IP: c.first, Ticket: "ticket"}
	data, err := json.Marshal(ep)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".json", data, 0600); err != nil {
		t.Fatal(err)
	}
	c.records[path] = ep
	reader.err = errors.New("list failed")
	reconcile(1, 1)
	reader.err = nil
	reconcile(1, 3) // retry even without another event
	reconcile(1, 0)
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
	c := ruleset{pool: "10.0.0.2-10.0.0.5", index: policyIndex{pods: map[netip.Addr]podIP{pod.ip: pod}}, applied: make(map[string]appliedTable)}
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
