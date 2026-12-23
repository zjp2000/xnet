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
	syncRoutes func(subnet.Config, []datapath.HostGWPeer) error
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
	selectedIP := func(node *core.Node) net.IP { return hostGWPeer(node).IP }
	return cache.ResourceEventHandlerFuncs{
		AddFunc:    func(any) { trigger() },
		DeleteFunc: func(any) { trigger() },
		UpdateFunc: func(oldObj, newObj any) {
			old, next := oldObj.(*core.Node), newObj.(*core.Node)
			if old.UID != next.UID || old.Spec.PodCIDR != next.Spec.PodCIDR || (next.Name != local && !selectedIP(old).Equal(selectedIP(next))) {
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

func (c *NodeController) SyncRoutes() error {
	nodes, err := c.lister.List(labels.Everything())
	if err != nil {
		return fmt.Errorf("list Nodes from informer cache: %w", err)
	}
	podNet, err := subnet.ParseIPv4CIDR("podCIDR", c.network.conf.PodCIDR)
	if err != nil {
		return err
	}
	localNet, err := subnet.ParseIPv4CIDR("nodeCIDR", c.network.conf.NodeCIDR)
	if err != nil {
		return err
	}
	podBits, _ := podNet.Mask.Size()
	type nodeRange struct {
		name    string
		network *net.IPNet
	}
	ranges := []nodeRange{{name: c.local, network: localNet}}
	peers := make([]datapath.HostGWPeer, 0, len(nodes))
	for _, node := range nodes {
		if node.Name == c.local || node.Spec.PodCIDR == "" {
			continue
		}
		cidr, err := subnet.ParseIPv4CIDR("remote nodeCIDR", node.Spec.PodCIDR)
		if err != nil {
			return fmt.Errorf("node %q: %w", node.Name, err)
		}
		bits, _ := cidr.Mask.Size()
		if bits < podBits || !podNet.Contains(cidr.IP) {
			return fmt.Errorf("remote nodeCIDR %s is outside podCIDR %s", cidr, podNet)
		}
		for _, previous := range ranges {
			if previous.network.Contains(cidr.IP) || cidr.Contains(previous.network.IP) {
				return fmt.Errorf("overlapping node CIDRs %s (%s) and %s (%s)", cidr, node.Name, previous.network, previous.name)
			}
		}
		ranges = append(ranges, nodeRange{name: node.Name, network: cidr})
		peer := hostGWPeer(node)
		if peer.CIDR != "" && peer.IP != nil {
			peers = append(peers, peer)
		}
	}
	if err := c.syncRoutes(c.network.conf, peers); err != nil {
		return fmt.Errorf("sync host-gw routes: %w", err)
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
