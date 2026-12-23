package agent

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/kubernetes/fake"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"

	"github.com/zjp2000/xnet/internal/datapath"
	"github.com/zjp2000/xnet/internal/subnet"
)

func testNode(name, cidr string) *core.Node {
	return &core.Node{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: core.NodeSpec{PodCIDR: cidr}}
}

func TestNodeEventsWakeWithoutBlockingAndFilterNoise(t *testing.T) {
	wake := make(chan struct{}, 1)
	h := nodeEventHandler("local", wake)
	for range 1000 {
		h.AddFunc(testNode("remote", "172.24.1.0/24"))
	}
	if len(wake) != 1 {
		t.Fatalf("coalesced Add notifications = %d", len(wake))
	}
	<-wake
	h.DeleteFunc(cache.DeletedFinalStateUnknown{Key: "remote"})
	if len(wake) != 1 {
		t.Fatal("key-only deletion tombstone did not wake reconciler")
	}
	<-wake
	old := testNode("remote", "172.24.1.0/24")
	old.UID = "same"
	old.Status.Addresses = []core.NodeAddress{{Type: core.NodeExternalIP, Address: "203.0.113.1"}, {Type: core.NodeInternalIP, Address: "2001:db8::1"}, {Type: core.NodeInternalIP, Address: "192.0.2.1"}, {Type: core.NodeInternalIP, Address: "192.0.2.14"}}
	next := old.DeepCopy()
	next.ResourceVersion = "new"
	next.Labels = map[string]string{"unrelated": "value"}
	next.Status.Addresses[0].Address = "203.0.113.2"
	next.Status.Addresses[1].Address = "2001:db8::2"
	next.Status.Addresses[3].Address = "192.0.2.15"
	h.UpdateFunc(old, next)
	if len(wake) != 0 {
		t.Fatal("irrelevant update woke reconciler")
	}
	next.Status.Addresses[2].Address = "192.0.2.2"
	h.UpdateFunc(old, next)
	if len(wake) != 1 {
		t.Fatal("selected IPv4 InternalIP update did not wake reconciler")
	}
	<-wake
	next = old.DeepCopy()
	next.UID = "replacement"
	h.UpdateFunc(old, next)
	if len(wake) != 1 {
		t.Fatal("same-name recreation did not wake reconciler")
	}
}

func TestNodeInformerUpdatesOnePeer(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	local := testNode("local", "172.24.0.0/24")
	remote := testNode("remote", "172.24.1.0/24")
	remote.Status.Addresses = []core.NodeAddress{{Type: core.NodeExternalIP, Address: "203.0.113.1"}, {Type: core.NodeInternalIP, Address: "2001:db8::1"}, {Type: core.NodeInternalIP, Address: "192.0.2.102"}}
	kube := fake.NewSimpleClientset(local, remote, testNode("pending", ""), testNode("no-address", "172.24.2.0/24"))
	n := &NodeNetwork{conf: subnet.Config{PodCIDR: "172.24.0.0/21", NodeCIDR: local.Spec.PodCIDR}}
	c := NewNodeController(local.Name, n)
	calls := make(chan []datapath.HostGWPeer, 16)
	c.syncRoutes = func(_ subnet.Config, local string, peers []datapath.HostGWPeer) error {
		if local != "local" {
			t.Fatal(local)
		}
		calls <- append([]datapath.HostGWPeer(nil), peers...)
		return nil
	}
	if err := c.Start(ctx, kube); err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); <-c.done }()
	if err := c.SyncRoutes(); err != nil {
		t.Fatal(err)
	}
	gotByName := make(map[string]datapath.HostGWPeer)
	for _, peer := range <-calls {
		gotByName[peer.Name] = peer
	}
	if len(gotByName) != 2 || gotByName["remote"].CIDR != remote.Spec.PodCIDR || !gotByName["remote"].IP.Equal(net.ParseIP("192.0.2.102")) ||
		gotByName["no-address"].CIDR != "172.24.2.0/24" || gotByName["no-address"].IP != nil {
		t.Fatalf("initial peer snapshot = %v", gotByName)
	}
	for {
		select {
		case <-c.wake:
		default:
			goto drained
		}
	}
drained:
	api := kube.CoreV1().Nodes()
	waitCache := func(check func() bool) {
		t.Helper()
		deadline := time.NewTimer(2 * time.Second)
		defer deadline.Stop()
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		for {
			if check() {
				return
			}
			select {
			case <-deadline.C:
				t.Fatal("Node informer did not apply update")
			case <-ticker.C:
			}
		}
	}
	changed := remote.DeepCopy()
	changed.Status.Addresses[2].Address = "192.0.2.110"
	if _, err := api.UpdateStatus(ctx, changed, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-c.wake:
	case <-ctx.Done():
		t.Fatal("InternalIP update did not wake reconciler")
	}
	if err := c.SyncRoutes(); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, peer := range <-calls {
		if peer.Name == remote.Name && peer.IP.Equal(net.ParseIP("192.0.2.110")) {
			found = true
		}
	}
	if !found {
		t.Fatal("route snapshot omitted the updated InternalIP")
	}

	create := testNode("new", "172.24.3.0/24")
	create.Status.Addresses = remote.Status.Addresses
	if _, err := api.Create(ctx, create, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-c.wake:
	case <-ctx.Done():
		t.Fatal("Add did not wake reconciler")
	}
	if err := c.SyncRoutes(); err != nil {
		t.Fatal(err)
	}
	if got := <-calls; len(got) != 3 {
		t.Fatalf("Add snapshot = %v", got)
	}
	// A burst may trigger several rounds, but every round reads the latest cache state.
	for i := 4; i < 8; i++ {
		create = create.DeepCopy()
		create.Spec.PodCIDR = net.IPv4(172, 24, byte(i), 0).String() + "/24"
		if _, err := api.Update(ctx, create, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	waitCache(func() bool {
		node, err := c.lister.Get("new")
		return err == nil && node.Spec.PodCIDR == create.Spec.PodCIDR
	})
	if err := c.SyncRoutes(); err != nil {
		t.Fatal(err)
	}
	got := <-calls
	if len(got) != 3 {
		t.Fatalf("burst snapshot count=%d peers=%v", len(got), got)
	}
	var latest datapath.HostGWPeer
	for _, peer := range got {
		if peer.CIDR == create.Spec.PodCIDR {
			latest = peer
		}
	}
	if latest.CIDR == "" {
		t.Fatalf("snapshot omitted latest Node CIDR %s: %v", create.Spec.PodCIDR, got)
	}
}

func TestNodeControllerStopsOnInvalidLocalState(t *testing.T) {
	for _, tc := range []struct {
		name string
		node *core.Node
		want string
	}{
		{"deleted", nil, `node "local" not found`},
		{"lost CIDR", testNode("local", ""), "local node lost its PodCIDR"},
		{"changed CIDR", testNode("local", "172.24.1.0/24"), "local node PodCIDR changed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			if tc.node != nil {
				if err := indexer.Add(tc.node); err != nil {
					t.Fatal(err)
				}
			}
			c := &NodeController{
				local: "local", network: &NodeNetwork{configured: true, conf: subnet.Config{NodeCIDR: "172.24.0.0/24"}},
				lister: corelisters.NewNodeLister(indexer),
				syncRoutes: func(subnet.Config, string, []datapath.HostGWPeer) error {
					t.Fatal("route sync after invalid local state")
					return nil
				},
			}
			if err := c.SyncRoutes(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("first sync = %v, want %q", err, tc.want)
			}
			ready := make(chan struct{})
			close(ready)
			err := runLoopWithIntervals(t.Context(), c, c.network, ready, nil, time.Hour, time.Hour)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("controller run = %v, want %q", err, tc.want)
			}
		})
	}
}

type failedNodeLister struct {
	corelisters.NodeLister
	err error
}

func (l failedNodeLister) List(labels.Selector) ([]*core.Node, error) { return nil, l.err }

func TestNodeControllerPropagatesListAndDatapathErrors(t *testing.T) {
	failure := errors.New("injected failure")
	c := &NodeController{lister: failedNodeLister{err: failure}}
	if err := c.SyncRoutes(); !errors.Is(err, failure) || !strings.Contains(err.Error(), "list Nodes") {
		t.Fatalf("list error = %v", err)
	}
	c = runtimeController(t, &NodeNetwork{}, func(_ subnet.Config, _ string, peers []datapath.HostGWPeer) error {
		if len(peers) != 0 {
			t.Fatalf("expected legal empty snapshot, got %v", peers)
		}
		return failure
	})
	if err := c.SyncRoutes(); !errors.Is(err, failure) || !strings.Contains(err.Error(), "sync host-gw routes") {
		t.Fatalf("datapath error = %v", err)
	}
}

func TestNodeControllerWaitsForCIDRAndRejectsInvalidLocalState(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	local := testNode("local", "")
	kube := fake.NewSimpleClientset(local)
	n := &NodeNetwork{conf: subnet.Config{PodCIDR: "172.24.0.0/21"}}
	c := NewNodeController("local", n)
	initialized := make(chan string, 1)
	c.initialize = func(_ context.Context, cidr string) error {
		initialized <- cidr
		n.conf.NodeCIDR, n.configured = cidr, true
		return nil
	}
	if err := c.Start(ctx, kube); err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); <-c.done }()
	done := make(chan error, 1)
	go func() { done <- c.Initialize(ctx) }()
	select {
	case cidr := <-initialized:
		t.Fatalf("initialized empty CIDR %q", cidr)
	default:
	}
	if _, err := kube.CoreV1().Nodes().Update(ctx, testNode("local", "172.24.0.0/24"), metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	select {
	case cidr := <-initialized:
		if cidr != "172.24.0.0/24" {
			t.Fatalf("initialized %q", cidr)
		}
	case <-ctx.Done():
		t.Fatal("CIDR update was not observed")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("initialize did not return")
	}
	changed := testNode("local", "172.24.1.0/24")
	if _, err := kube.CoreV1().Nodes().Update(ctx, changed, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(2 * time.Second)
	for {
		if err := c.checkLocal(); err != nil {
			if got := err.Error(); !strings.Contains(got, "local node PodCIDR changed") {
				t.Fatalf("local-state error = %v", err)
			}
			break
		}
		select {
		case <-deadline:
			t.Fatal("invalid local CIDR was not detected")
		case <-time.After(time.Millisecond):
		}
	}
}
