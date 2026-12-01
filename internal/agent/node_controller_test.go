package agent

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"github.com/zjp2000/xnet/internal/datapath"
	"github.com/zjp2000/xnet/internal/subnet"
)

func testNode(name, cidr string) *core.Node {
	return &core.Node{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: core.NodeSpec{PodCIDR: cidr}}
}

func TestNodeControllerSyncsRemoteDeletion(t *testing.T) {
	local := testNode("local", "172.24.0.0/24")
	remote := testNode("remote", "172.24.1.0/24")
	remote.Status.Addresses = []core.NodeAddress{
		{Type: core.NodeExternalIP, Address: "203.0.113.1"},
		{Type: core.NodeInternalIP, Address: "2001:db8::1"},
		{Type: core.NodeInternalIP, Address: "192.168.20.102"},
	}
	kube := fake.NewClientBuilder().WithObjects(local, remote, testNode("pending", ""), testNode("no-address", "172.24.2.0/24")).Build()
	n := &NodeNetwork{configured: true, conf: subnet.Config{NodeCIDR: local.Spec.PodCIDR}}
	n.conf.Master.Type, n.conf.Master.Mode = "ipvlan", "l3s"
	var snapshots [][]datapath.HostGWPeer
	ctx, fail := context.WithCancelCause(t.Context())
	defer fail(nil)
	c := NodeController{Reader: kube, local: local.Name, network: n, watchPeers: true, fail: fail,
		syncHostGWRoutes: func(_ subnet.Config, peers []datapath.HostGWPeer) error {
			snapshots = append(snapshots, peers)
			return nil
		},
	}
	reqs := c.requests(ctx, remote)
	if len(reqs) != 1 || reqs[0].Name == local.Name {
		t.Fatalf("remote requests: %v", reqs)
	}
	_, _ = c.Reconcile(ctx, reqs[0])
	if err := kube.Delete(ctx, remote); err != nil {
		t.Fatal(err)
	}
	_, _ = c.Reconcile(ctx, reqs[0])
	if err := context.Cause(ctx); err != nil {
		t.Fatal(err)
	}
	if len(snapshots) != 2 || len(snapshots[0]) != 1 || len(snapshots[1]) != 0 ||
		snapshots[0][0].CIDR != remote.Spec.PodCIDR || !snapshots[0][0].IP.Equal(net.ParseIP("192.168.20.102")) {
		t.Fatalf("unexpected snapshots before/after deletion: %v", snapshots)
	}
}

func TestNodeControllerStopsOnInvalidLocalState(t *testing.T) {
	for _, tc := range []struct{ name, cidr, want string }{
		{"lost CIDR", "", "lost its PodCIDR"},
		{"changed CIDR", "172.24.1.0/24", "local node PodCIDR changed"},
		{"deleted", "", `node "local" not found or deleted`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			builder := fake.NewClientBuilder()
			if tc.name != "deleted" {
				builder.WithObjects(testNode("local", tc.cidr))
			}
			ctx, fail := context.WithCancelCause(t.Context())
			defer fail(nil)
			c := NodeController{Reader: builder.Build(), local: "local", fail: fail,
				network: &NodeNetwork{configured: true, conf: subnet.Config{NodeCIDR: "172.24.0.0/24"}},
			}
			result, err := c.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: "local"}})
			if cause := context.Cause(ctx); err != nil || result != (ctrl.Result{}) || cause == nil || !strings.Contains(cause.Error(), tc.want) {
				t.Fatalf("result=%v error=%v cause=%v; want fatal %q", result, err, cause, tc.want)
			}
		})
	}
}

func TestNodeControllerPublishesOnlyAfterPolicyReady(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "cni-src"), filepath.Join(dir, "cni-dst")
	if err := os.WriteFile(src, []byte("test cni"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XNET_FILES_TO_COPY_ON_BOOT", src+":"+dst)
	local := testNode("local", "172.24.0.0/24")
	n := &NodeNetwork{configured: true, conf: subnet.Config{PodCIDR: "172.24.0.0/21", NodeCIDR: local.Spec.PodCIDR}, subnetFile: filepath.Join(dir, "subnet.json")}
	n.conf.Master.Type, n.conf.Master.Mode = "ipvlan", "l3s"
	c := NodeController{Reader: fake.NewClientBuilder().WithObjects(local).Build(), local: local.Name, network: n,
		policyReady: make(chan struct{}), localEvents: make(chan event.GenericEvent, 1),
		syncHostGWRoutes: func(subnet.Config, []datapath.HostGWPeer) error { return nil },
	}
	if err := c.reconcile(t.Context(), local.Name); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{n.subnetFile, dst} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("before policy ready: %s: expected no file, got %v", path, err)
		}
	}
	c.MarkPolicyReady()
	select {
	case e := <-c.localEvents:
		if e.Object.GetName() != local.Name {
			t.Fatalf("policy ready queued %q, want %q", e.Object.GetName(), local.Name)
		}
	default:
		t.Fatal("policy ready did not queue a local reconcile")
	}
	if err := c.reconcile(t.Context(), local.Name); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{n.subnetFile, dst} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("after policy ready: %s: %v", path, err)
		}
	}
}
