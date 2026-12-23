package agent

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/zjp2000/xnet/internal/datapath"
	"github.com/zjp2000/xnet/internal/subnet"
)

func testNode(name, cidr string) *core.Node {
	return &core.Node{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: core.NodeSpec{PodCIDR: cidr}}
}

func TestNodeInformerUpdatesOnePeer(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	local := testNode("local", "172.24.0.0/24")
	remote := testNode("remote", "172.24.1.0/24")
	remote.Status.Addresses = []core.NodeAddress{
		{Type: core.NodeExternalIP, Address: "203.0.113.1"},
		{Type: core.NodeInternalIP, Address: "2001:db8::1"},
		{Type: core.NodeInternalIP, Address: "192.0.2.102"},
	}
	kube := fake.NewSimpleClientset(local, remote, testNode("pending", ""), testNode("no-address", "172.24.2.0/24"))
	nodesAPI := kube.CoreV1().Nodes()
	watching := make(chan struct{})
	kube.PrependWatchReactor("nodes", func(action k8stesting.Action) (bool, watch.Interface, error) {
		w, err := kube.Tracker().Watch(core.SchemeGroupVersion.WithResource("nodes"), "")
		close(watching)
		return true, w, err
	})

	dir := t.TempDir()
	paths := testCNIPaths(t)
	dst := paths.configDst
	n := &NodeNetwork{
		conf:       subnet.Config{PodCIDR: "172.24.0.0/21", ServiceCIDR: "172.23.0.0/24", MasterInterface: "eth0"},
		subnetFile: filepath.Join(dir, "subnet.json"),
		cni:        paths,
	}
	c := NewNodeController(local.Name, n)
	c.initialize = func(cidr string) error {
		n.conf.NodeCIDR, n.configured = cidr, true
		return nil
	}
	initial := make(chan []datapath.HostGWPeer, 1)
	c.syncHostGWRoutes = func(_ subnet.Config, peers []datapath.HostGWPeer) error {
		select {
		case initial <- peers:
		case <-ctx.Done():
		}
		return nil
	}
	type delta struct{ old, next datapath.HostGWPeer }
	deltas := make(chan delta)
	c.updateHostGWRoute = func(_ subnet.Config, old, next datapath.HostGWPeer) error {
		select {
		case deltas <- delta{old, next}:
		case <-ctx.Done():
		}
		return nil
	}
	startedPolicy := make(chan struct{})
	done := make(chan struct{})
	var runErr error
	go func() {
		defer close(done)
		runErr = c.Run(ctx, kube, func(subnet.Config) { close(startedPolicy) })
	}()
	defer func() { cancel(); <-done }()

	wait := func(ch <-chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case <-done:
			t.Fatalf("informer stopped: %v", runErr)
		case <-ctx.Done():
			t.Fatal("timed out waiting for informer")
		}
	}
	wait(watching)
	wait(startedPolicy)
	// Initialization has the binary and both dependencies even though policy is not ready yet.
	for _, path := range []string{paths.xnetTarget(), filepath.Join(paths.binDir, "ipvlan"), filepath.Join(paths.binDir, "host-local")} {
		if _, err := os.Stat(path); err != nil {
			t.Fatal(err)
		}
	}
	peer := hostGWPeer(remote)
	select {
	case got := <-initial:
		if len(got) != 1 || got[0].CIDR != remote.Spec.PodCIDR || !got[0].IP.Equal(net.ParseIP("192.0.2.102")) {
			t.Fatalf("initial peers = %v", got)
		}
	default:
		t.Fatal("policy started before the initial route sync")
	}
	for _, path := range []string{n.subnetFile, dst} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("before policy ready: %s: expected no file, got %v", path, err)
		}
	}

	checkDelta := func(old, next datapath.HostGWPeer) {
		t.Helper()
		select {
		case got := <-deltas:
			if got.old.CIDR != old.CIDR || !got.old.IP.Equal(old.IP) || got.next.CIDR != next.CIDR || !got.next.IP.Equal(next.IP) {
				t.Fatalf("delta = %+v, want old=%+v next=%+v", got, old, next)
			}
		case <-done:
			t.Fatalf("informer stopped: %v", runErr)
		case <-ctx.Done():
			t.Fatal("timed out waiting for route change")
		}
	}
	add := testNode("new", "172.24.3.0/24")
	add.Status.Addresses = remote.Status.Addresses
	empty := datapath.HostGWPeer{}
	if _, err := nodesAPI.Create(ctx, add, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	checkDelta(empty, hostGWPeer(add))

	// Status/metadata that do not change the selected route must not touch the datapath.
	next := remote.DeepCopy()
	next.Labels = map[string]string{"example.com/tag": "yes"}
	if _, err := nodesAPI.Update(ctx, next, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	next.Status.Addresses[2].Address = "192.0.2.103"
	if _, err := nodesAPI.Update(ctx, next, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	checkDelta(peer, hostGWPeer(next))
	peer = hostGWPeer(next)
	next.Spec.PodCIDR = "172.24.4.0/24"
	if _, err := nodesAPI.Update(ctx, next, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	checkDelta(peer, hostGWPeer(next))
	peer = hostGWPeer(next)
	next.Status.Addresses = next.Status.Addresses[:2]
	if _, err := nodesAPI.Update(ctx, next, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	checkDelta(peer, empty)
	if err := nodesAPI.Delete(ctx, add.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	checkDelta(hostGWPeer(add), empty)

	c.MarkPolicyReady()
	for _, path := range []string{n.subnetFile, dst} {
		for {
			if _, err := os.Stat(path); err == nil {
				break
			} else if !os.IsNotExist(err) {
				t.Fatal(err)
			}
			select {
			case <-done:
				t.Fatalf("informer stopped: %v", runErr)
			case <-ctx.Done():
				t.Fatalf("after policy ready: %s was not published", path)
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	select {
	case got := <-initial:
		t.Fatalf("unexpected full route sync: %v", got)
	default:
	}

	overlap := testNode("overlap", "172.24.5.0/24")
	overlap.Status.Addresses = remote.Status.Addresses
	next.Status.Addresses = remote.Status.Addresses
	next.Spec.PodCIDR = "172.24.4.0/23"
	if _, err := nodesAPI.Update(ctx, next, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	checkDelta(empty, hostGWPeer(next))
	if _, err := nodesAPI.Create(ctx, overlap, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-deltas:
		t.Fatalf("attempted to apply an overlapping route: %+v", got)
	case <-done:
		if runErr == nil || !strings.Contains(runErr.Error(), "overlapping node CIDRs") {
			t.Fatalf("run error = %v, want overlapping node CIDRs", runErr)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for informer to reject an overlapping peer")
	}
}

func TestNodeControllerStopsOnInvalidLocalState(t *testing.T) {
	for _, tc := range []struct{ name, cidr, want string }{
		{"lost CIDR", "", "lost its PodCIDR"},
		{"changed CIDR", "172.24.1.0/24", "local node PodCIDR changed"},
		{"deleted", "", `node "local" not found or deleted`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			kube := fake.NewSimpleClientset()
			if tc.name != "deleted" {
				if _, err := kube.CoreV1().Nodes().Create(ctx, testNode("local", tc.cidr), metav1.CreateOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			c := NewNodeController("local", &NodeNetwork{configured: true, conf: subnet.Config{NodeCIDR: "172.24.0.0/24"}})
			if err := c.Run(ctx, kube, nil); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("run error = %v, want %q", err, tc.want)
			}
		})
	}
}
