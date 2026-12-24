package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"

	"github.com/zjp2000/xnet/internal/datapath"
	"github.com/zjp2000/xnet/internal/subnet"
)

func runtimeController(t *testing.T, n *NodeNetwork, syncRoutes func(subnet.Config, string, []datapath.HostGWPeer) error) *NodeController {
	t.Helper()
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	if err := indexer.Add(testNode("local", n.conf.NodeCIDR)); err != nil {
		t.Fatal(err)
	}
	return &NodeController{local: "local", network: n, wake: make(chan struct{}, 1), lister: corelisters.NewNodeLister(indexer), syncRoutes: syncRoutes}
}

func TestRunLoopRetriesRemoteRouteFailureWithoutNodeEvent(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	n := &NodeNetwork{configured: true, subnetPublished: true, conf: subnet.Config{PodCIDR: "172.24.0.0/21", NodeCIDR: "172.24.0.0/24"}}
	var calls atomic.Int32
	c := runtimeController(t, n, func(subnet.Config, string, []datapath.HostGWPeer) error {
		if calls.Add(1) == 1 {
			return errors.New("temporary route failure")
		}
		return nil
	})
	done := make(chan error, 1)
	c.wake <- struct{}{}
	go func() { done <- runLoopWithIntervals(ctx, c, n, nil, time.Hour, 5*time.Millisecond) }()
	deadline := time.After(2 * time.Second)
	for calls.Load() < 2 {
		select {
		case err := <-done:
			t.Fatalf("run loop exited after remote failure: %v", err)
		case <-deadline:
			t.Fatalf("retry did not happen, calls=%d", calls.Load())
		case <-time.After(time.Millisecond):
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("run loop did not stop")
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("route syncs after stop = %d, want no background writes", got)
	}
}

func TestRunLoopPeriodicallyRechecksWithoutNodeEvent(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	n := &NodeNetwork{subnetPublished: true}
	checked := false
	c := runtimeController(t, n, func(subnet.Config, string, []datapath.HostGWPeer) error {
		checked = true
		cancel()
		return nil
	})
	if err := runLoopWithIntervals(ctx, c, n, nil, 10*time.Millisecond, time.Hour); !errors.Is(err, context.Canceled) || !checked {
		t.Fatalf("periodic sync=%t, err=%v", checked, err)
	}
}

func TestRunLoopWaitsForSuccessfulRouteRecheckBeforePolicyPublish(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	path := filepath.Join(t.TempDir(), "subnet.json")
	n := &NodeNetwork{configured: true, subnetFile: path, conf: subnet.Config{PodCIDR: "172.24.0.0/21", ServiceCIDR: "172.23.0.0/24", NodeCIDR: "172.24.0.0/24", MasterInterface: "eth0"}}
	var calls atomic.Int32
	c := runtimeController(t, n, func(subnet.Config, string, []datapath.HostGWPeer) error {
		if calls.Add(1) == 1 {
			return errors.New("route conflict")
		}
		return nil
	})
	ready := make(chan struct{})
	close(ready)
	done := make(chan error, 1)
	go func() { done <- runLoopWithIntervals(ctx, c, n, ready, time.Second, 5*time.Millisecond) }()
	deadline := time.After(2 * time.Second)
	for {
		if _, err := os.Stat(path); err == nil {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("run loop exited before publish: %v", err)
		case <-deadline:
			t.Fatal("successful retry did not publish subnet")
		case <-time.After(time.Millisecond):
		}
	}
	if calls.Load() < 2 {
		t.Fatalf("published before route retry: calls=%d", calls.Load())
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("run loop did not stop")
	}
}

func TestRunLoopLocalCIDRFailureIsFatal(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	n := &NodeNetwork{configured: true, subnetPublished: true, conf: subnet.Config{PodCIDR: "172.24.0.0/21", NodeCIDR: "172.24.0.0/24"}}
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	if err := indexer.Add(&core.Node{ObjectMeta: metav1.ObjectMeta{Name: "local"}, Spec: core.NodeSpec{PodCIDR: "172.24.1.0/24"}}); err != nil {
		t.Fatal(err)
	}
	c := &NodeController{local: "local", network: n, lister: corelisters.NewNodeLister(indexer), syncRoutes: func(subnet.Config, string, []datapath.HostGWPeer) error {
		t.Fatal("route write after invalid local state")
		return nil
	}}
	if err := runLoopWithIntervals(ctx, c, n, nil, time.Millisecond, time.Millisecond); err == nil {
		t.Fatal("local CIDR change was ignored")
	}
}

func TestRunLoopProcessesRoutesBeforePolicyReadyWithoutPublishing(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	path := filepath.Join(t.TempDir(), "subnet.json")
	n := &NodeNetwork{subnetFile: path, conf: subnet.Config{PodCIDR: "172.24.0.0/21", ServiceCIDR: "172.23.0.0/24", NodeCIDR: "172.24.0.0/24", MasterInterface: "eth0"}}
	called := make(chan struct{}, 1)
	c := runtimeController(t, n, func(subnet.Config, string, []datapath.HostGWPeer) error {
		called <- struct{}{}
		return nil
	})
	ready := make(chan struct{})
	done := make(chan error, 1)
	c.wake <- struct{}{}
	go func() { done <- runLoopWithIntervals(ctx, c, n, ready, time.Hour, time.Hour) }()
	select {
	case <-called:
	case <-time.After(time.Second):
		t.Fatal("route event was not processed before policy readiness")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("subnet published before policy readiness: %v", err)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("run loop stop = %v", err)
	}
}

func TestRunLoopPublishesOnlyOnceAfterReady(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	path := filepath.Join(t.TempDir(), "subnet.json")
	n := &NodeNetwork{subnetFile: path, conf: subnet.Config{PodCIDR: "172.24.0.0/21", ServiceCIDR: "172.23.0.0/24", NodeCIDR: "172.24.0.0/24", MasterInterface: "eth0"}}
	var calls atomic.Int32
	c := runtimeController(t, n, func(subnet.Config, string, []datapath.HostGWPeer) error {
		calls.Add(1)
		return nil
	})
	ready := make(chan struct{})
	close(ready)
	done := make(chan error, 1)
	go func() { done <- runLoopWithIntervals(ctx, c, n, ready, time.Hour, time.Hour) }()
	deadline := time.After(time.Second)
	for {
		if _, err := os.Stat(path); err == nil {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("run loop exited before publish: %v", err)
		case <-deadline:
			t.Fatal("policy readiness did not publish subnet")
		case <-time.After(time.Millisecond):
		}
	}
	if err := os.WriteFile(path, []byte("marker"), 0600); err != nil {
		t.Fatal(err)
	}
	before := calls.Load()
	c.wake <- struct{}{}
	deadline = time.After(time.Second)
	for calls.Load() == before {
		select {
		case err := <-done:
			t.Fatalf("run loop exited after wake: %v", err)
		case <-deadline:
			t.Fatal("wake did not trigger route reconciliation")
		case <-time.After(time.Millisecond):
		}
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "marker" {
		t.Fatalf("published subnet was rewritten: %q, %v", got, err)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("run loop stop = %v", err)
	}
}

func TestRunLoopReturnsCancellationCause(t *testing.T) {
	ctx, cancel := context.WithCancelCause(t.Context())
	cause := errors.New("policy failed")
	cancel(cause)
	n := &NodeNetwork{subnetPublished: true}
	c := runtimeController(t, n, func(subnet.Config, string, []datapath.HostGWPeer) error { return nil })
	if err := runLoopWithIntervals(ctx, c, n, nil, time.Hour, time.Hour); !errors.Is(err, cause) {
		t.Fatalf("run loop error = %v, want cause %v", err, cause)
	}
}
