package agent

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"slices"
	"sync"
	"time"

	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	coreinformers "k8s.io/client-go/informers/core/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"

	"github.com/zjp2000/xnet/internal/datapath"
	"github.com/zjp2000/xnet/internal/subnet"
)

// NodeController watches the local Node and, for ipvlan l3s, maintains peer routes.
type NodeController struct {
	local             string
	network           *NodeNetwork
	policyReady       chan struct{}
	initialize        func(string) error
	syncHostGWRoutes  func(subnet.Config, []datapath.HostGWPeer) error
	updateHostGWRoute func(subnet.Config, datapath.HostGWPeer, datapath.HostGWPeer) error
}

func NewNodeController(nodeName string, network *NodeNetwork) *NodeController {
	return &NodeController{
		local: nodeName, network: network, policyReady: make(chan struct{}),
		initialize: network.initialize, syncHostGWRoutes: datapath.SyncHostGWRoutes,
		updateHostGWRoute: datapath.UpdateHostGWRoute,
	}
}

// MarkPolicyReady is called once after the initial policy sync.
func (c *NodeController) MarkPolicyReady() { close(c.policyReady) }

type nodeChange struct {
	name string
	node *core.Node // nil for a delete
}

// Run processes changes serially, and stops the informer before returning for host cleanup.
func (c *NodeController) Run(ctx context.Context, kube kubernetes.Interface, startPolicy func(subnet.Config)) error {
	n := c.network
	watchPeers := n.conf.IPvlanL3()
	var policyReady <-chan struct{}
	if startPolicy != nil {
		policyReady = c.policyReady
		// Do not serve old CNI configuration while waiting for the policy caches.
		if err := removeFile(n.subnetFile); err != nil {
			return err
		}
	}
	informer := coreinformers.NewFilteredNodeInformer(kube, 0, nil, func(opts *metav1.ListOptions) {
		if !watchPeers {
			opts.FieldSelector = fields.OneTermEqualSelector("metadata.name", c.local).String()
		}
	})
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer func() {
		cancel()
		wg.Wait()
	}()
	changes := make(chan nodeChange)
	send := func(name string, node *core.Node) {
		select {
		case changes <- nodeChange{name, node}:
		case <-ctx.Done():
		}
	}
	handler, err := informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj any) {
			node := obj.(*core.Node)
			send(node.Name, node)
		},
		UpdateFunc: func(oldObj, newObj any) {
			old, node := oldObj.(*core.Node), newObj.(*core.Node)
			if old.UID != node.UID || old.Spec.PodCIDR != node.Spec.PodCIDR ||
				(watchPeers && node.Name != c.local && !slices.Equal(old.Status.Addresses, node.Status.Addresses)) {
				send(node.Name, node)
			}
		},
		DeleteFunc: func(obj any) {
			// A relist can report a deletion as a tombstone containing only the key.
			if name, err := cache.DeletionHandlingMetaNamespaceKeyFunc(obj); err == nil {
				send(name, nil)
			}
		},
	})
	if err != nil {
		return err
	}
	wg.Go(func() { informer.RunWithContext(ctx) })
	syncCtx, stopSync := context.WithTimeout(ctx, 2*time.Minute)
	defer stopSync()
	synced := make(chan bool, 1)
	wg.Go(func() { synced <- cache.WaitForCacheSync(syncCtx.Done(), handler.HasSynced) })

	// Consume the initial events while waiting for the handler (not just the store) to sync.
	peers := make(map[string]datapath.HostGWPeer)
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return nil
		case ok := <-synced:
			if !ok {
				if ctx.Err() != nil {
					return nil
				}
				return fmt.Errorf("sync Node informer: %w", syncCtx.Err())
			}
			synced = nil
			stopSync()
		case <-policyReady:
			policyReady = nil
		case change := <-changes:
			if change.name != c.local {
				if watchPeers && ctx.Err() == nil {
					if err := c.syncPeer(peers, change); err != nil {
						return err
					}
				}
				continue
			}
		}
		if synced == nil && ctx.Err() == nil {
			// Check the current local state before publishing, even if a delete is queued.
			obj, exists, err := informer.GetStore().GetByKey(c.local)
			if err != nil {
				return err
			}
			var local *core.Node
			if exists {
				local = obj.(*core.Node)
			}
			if err := c.syncLocal(ctx, local, peers, startPolicy, policyReady == nil); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *NodeController) syncLocal(ctx context.Context, local *core.Node, peers map[string]datapath.HostGWPeer, startPolicy func(subnet.Config), policyReady bool) error {
	n := c.network
	if local == nil {
		return fmt.Errorf("node %q not found or deleted", c.local)
	}
	cidr := local.Spec.PodCIDR
	if n.configured {
		switch {
		case cidr == "":
			return errors.New("local node lost its PodCIDR")
		case cidr != n.conf.NodeCIDR:
			return fmt.Errorf("local node PodCIDR changed from %q to %q; drain the node before changing its PodCIDR", n.conf.NodeCIDR, cidr)
		}
	} else {
		if cidr == "" {
			if n.conf.IPvlanL3() {
				return removeFile(n.subnetFile)
			}
			return nil
		}
		if err := c.initialize(cidr); err != nil {
			return err
		}
		if n.conf.IPvlanL3() {
			if err := c.syncHostGWRoutes(n.conf, slices.Collect(maps.Values(peers))); err != nil {
				return err
			}
		}
		if startPolicy != nil {
			startPolicy(n.conf)
			return nil
		}
	}
	if n.published || !policyReady || ctx.Err() != nil {
		return nil
	}
	return n.publish()
}

func (c *NodeController) syncPeer(peers map[string]datapath.HostGWPeer, change nodeChange) error {
	old, next := peers[change.name], hostGWPeer(change.node)
	if old.CIDR == next.CIDR && old.IP.Equal(next.IP) {
		return nil
	}
	if c.network.configured {
		// Check intended peer ranges even if a peer's route has disappeared from the kernel.
		if dst, err := netip.ParsePrefix(next.CIDR); err == nil && old.CIDR != next.CIDR {
			for name, peer := range peers {
				if name != change.name {
					prefix, _ := netip.ParsePrefix(peer.CIDR) // Already validated before applying.
					if dst.Overlaps(prefix) {
						return fmt.Errorf("overlapping node CIDRs %s (%s) and %s (%s)", dst, change.name, prefix, name)
					}
				}
			}
		}
		if err := c.updateHostGWRoute(c.network.conf, old, next); err != nil {
			return fmt.Errorf("update host-gw route for node %q: %w", change.name, err)
		}
	}
	if next.CIDR == "" {
		delete(peers, change.name)
	} else {
		peers[change.name] = next
	}
	return nil
}

func hostGWPeer(node *core.Node) datapath.HostGWPeer {
	if node != nil && node.Spec.PodCIDR != "" {
		for _, addr := range node.Status.Addresses {
			if ip := net.ParseIP(addr.Address).To4(); addr.Type == core.NodeInternalIP && ip != nil {
				return datapath.HostGWPeer{CIDR: node.Spec.PodCIDR, IP: ip}
			}
		}
	}
	return datapath.HostGWPeer{}
}
