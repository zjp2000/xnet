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

	core "k8s.io/api/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/zjp2000/xnet/internal/policy/endpoint"
	"github.com/zjp2000/xnet/internal/subnet"
)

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
	c := ruleset{client: reader, dir: t.TempDir(), pool: pool, host: hostRules(pool, nil),
		first: netip.MustParseAddr("10.0.0.2"), last: netip.MustParseAddr("10.0.0.5")}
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
