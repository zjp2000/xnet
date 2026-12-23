package agent

import (
	"context"
	"errors"
	"fmt"
	"net"
	"time"

	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	coreinformers "k8s.io/client-go/informers/core/v1"
	"k8s.io/client-go/kubernetes"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"

	"github.com/zjp2000/xnet/internal/datapath"
	"github.com/zjp2000/xnet/internal/subnet"
)

// NodeController owns the Node informer and the latest cache-derived route snapshot.
type NodeController struct {
	local      string
	network    *NodeNetwork
	wake       chan struct{}
	lister     corelisters.NodeLister
	syncRoutes func(subnet.Config, string, []datapath.HostGWPeer) error
	initialize func(context.Context, string) error
	done       chan struct{}
}

func NewNodeController(nodeName string, network *NodeNetwork) *NodeController {
	return &NodeController{local: nodeName, network: network, wake: make(chan struct{}, 1), syncRoutes: datapath.SyncHostGWRoutes, initialize: network.initialize}
}

func nodeEventHandler(local string, wake chan<- struct{}) cache.ResourceEventHandlerFuncs {
	trigger := func() {
		select {
		case wake <- struct{}{}:
		default:
		}
	}
	return cache.ResourceEventHandlerFuncs{
		AddFunc:    func(any) { trigger() },
		DeleteFunc: func(any) { trigger() },
		UpdateFunc: func(oldObj, newObj any) {
			old, next := oldObj.(*core.Node), newObj.(*core.Node)
			if old.UID != next.UID || old.Spec.PodCIDR != next.Spec.PodCIDR || (next.Name != local && next.Spec.PodCIDR != "" && !ipv4InternalIP(old).Equal(ipv4InternalIP(next))) {
				trigger()
			}
		},
	}
}

// Start registers the one Node handler before starting its informer and waits only for its cache.
func (c *NodeController) Start(ctx context.Context, kube kubernetes.Interface) error {
	informer := coreinformers.NewNodeInformer(kube, 0, nil)
	handler, err := informer.AddEventHandler(nodeEventHandler(c.local, c.wake))
	if err != nil {
		return err
	}
	c.done = make(chan struct{})
	go func() { defer close(c.done); informer.RunWithContext(ctx) }()
	syncCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if !cache.WaitForCacheSync(syncCtx.Done(), handler.HasSynced) {
		if ctx.Err() != nil {
			if cause := context.Cause(ctx); cause != nil {
				return cause
			}
			return ctx.Err()
		}
		return fmt.Errorf("sync Node informer: %w", syncCtx.Err())
	}
	c.lister = corelisters.NewNodeLister(informer.GetIndexer())
	return nil
}

func (c *NodeController) localNode() (*core.Node, error) {
	if c.lister == nil {
		return nil, errors.New("Node informer cache is not synchronized")
	}
	node, err := c.lister.Get(c.local)
	if err != nil {
		return nil, fmt.Errorf("node %q not found: %w", c.local, err)
	}
	return node, nil
}

func (c *NodeController) checkLocal() error {
	node, err := c.localNode()
	if err != nil {
		return err
	}
	return c.validateLocal(node)
}

func (c *NodeController) validateLocal(node *core.Node) error {
	if node == nil {
		return fmt.Errorf("node %q not found in informer snapshot", c.local)
	}
	if !c.network.configured {
		return nil
	}
	if node.Spec.PodCIDR == "" {
		return errors.New("local node lost its PodCIDR")
	}
	if node.Spec.PodCIDR != c.network.conf.NodeCIDR {
		return fmt.Errorf("local node PodCIDR changed from %q to %q; drain the node before changing its PodCIDR", c.network.conf.NodeCIDR, node.Spec.PodCIDR)
	}
	return nil
}

// Initialize waits for PodCIDR allocation without imposing the informer sync deadline.
func (c *NodeController) Initialize(ctx context.Context) error {
	for {
		node, err := c.localNode()
		if err != nil {
			return err
		}
		if node.Spec.PodCIDR != "" {
			return c.initialize(ctx, node.Spec.PodCIDR)
		}
		select {
		case <-ctx.Done():
			if cause := context.Cause(ctx); cause != nil {
				return cause
			}
			return ctx.Err()
		case <-c.wake:
		}
	}
}

type localNodeStateError struct{ error }

func (c *NodeController) SyncRoutes() error {
	if c.lister == nil {
		return localNodeStateError{errors.New("Node informer cache is not synchronized")}
	}
	nodes, err := c.lister.List(labels.Everything())
	if err != nil {
		return fmt.Errorf("list Nodes from informer cache: %w", err)
	}
	var local *core.Node
	peers := make([]datapath.HostGWPeer, 0, len(nodes))
	for _, node := range nodes {
		if node.Name == c.local {
			local = node
		} else if node.Spec.PodCIDR != "" {
			peers = append(peers, datapath.HostGWPeer{Name: node.Name, CIDR: node.Spec.PodCIDR, IP: ipv4InternalIP(node)})
		}
	}
	if err := c.validateLocal(local); err != nil {
		return localNodeStateError{err}
	}
	if err := c.syncRoutes(c.network.conf, c.local, peers); err != nil {
		return fmt.Errorf("sync host-gw routes: %w", err)
	}
	return nil
}

func ipv4InternalIP(node *core.Node) net.IP {
	for _, addr := range node.Status.Addresses {
		if addr.Type == core.NodeInternalIP {
			if ip := net.ParseIP(addr.Address).To4(); ip != nil {
				return ip
			}
		}
	}
	return nil
}
