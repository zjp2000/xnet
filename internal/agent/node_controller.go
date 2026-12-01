package agent

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"

	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/source"

	"github.com/zjp2000/xnet/internal/datapath"
	"github.com/zjp2000/xnet/internal/subnet"
)

// NodeController reconciles local networking and, for ipvlan l3s, peer routes.
type NodeController struct {
	client.Reader
	local            string
	network          *NodeNetwork
	watchPeers       bool
	syncHostGWRoutes func(subnet.Config, []datapath.HostGWPeer) error
	localEvents      chan event.GenericEvent
	startPolicy      func(subnet.Config)
	policyReady      chan struct{}
	fail             context.CancelCauseFunc
}

func NewNodeController(nodeName string, network *NodeNetwork, fail context.CancelCauseFunc) *NodeController {
	return &NodeController{
		local: nodeName, network: network, fail: fail,
		watchPeers: network.conf.IPvlanL3(), syncHostGWRoutes: datapath.SyncHostGWRoutes,
	}
}

// SetupWithManager registers the Node watches before the manager starts.
func (c *NodeController) SetupWithManager(mgr ctrl.Manager, startPolicy func(subnet.Config)) error {
	c.Reader = mgr.GetCache()
	c.localEvents = make(chan event.GenericEvent, 1)
	c.enqueueLocal() // Check for the local Node even if the initial List is empty.
	if startPolicy != nil {
		c.startPolicy, c.policyReady = startPolicy, make(chan struct{})
		// The policy caches may block startup; do not serve an old subnet meanwhile.
		if err := removeFile(c.network.subnetFile); err != nil {
			return err
		}
	}

	// 初始状态如果 watches 和 watchesRawSource 都监听到本节点 node 事件，在加入 workqueue 的时候会去重，所以只会 reconcile 一次。
	return ctrl.NewControllerManagedBy(mgr).
		Named("xnet-node").
		// 监听节点变更事件
		Watches(&core.Node{}, handler.EnqueueRequestsFromMapFunc(c.requests), builder.WithPredicates(predicate.Funcs{
			UpdateFunc: func(e event.UpdateEvent) bool {
				old, next := e.ObjectOld.(*core.Node), e.ObjectNew.(*core.Node)
				// 只关心 node 的 uid  podCIDR 以及远端 Node 的 address 发生变化的情况。 node 其他字段的变更不关心。
				return old.UID != next.UID || old.Spec.PodCIDR != next.Spec.PodCIDR ||
					(next.Name != c.local && !slices.Equal(old.Status.Addresses, next.Status.Addresses))
			},
		})).
		// 监听进程内的 localEvents 事件
		WatchesRawSource(source.Channel(c.localEvents, &handler.EnqueueRequestForObject{})).
		Complete(c)
}

// MarkPolicyReady is called once after the initial policy sync to wake the node reconcile.
func (c *NodeController) MarkPolicyReady() {
	close(c.policyReady)
	c.enqueueLocal()
}

func (c *NodeController) enqueueLocal() {
	select {
	case c.localEvents <- event.GenericEvent{Object: &core.Node{ObjectMeta: metav1.ObjectMeta{Name: c.local}}}:
	default: // Already queued.
	}
}

func (c *NodeController) requests(_ context.Context, obj client.Object) []ctrl.Request {
	// 节点名入队
	if obj.GetName() == c.local {
		return []ctrl.Request{{NamespacedName: client.ObjectKey{Name: c.local}}}
	}
	// 批量的远端节点变更加入队列时会进行去重。这样只用 reconcile 一次就行。reconcile 中会拉取全量的 Node 资源对象
	// 如果不同的远端节点使用不同的 key ，那 reconcile 就会进行多次，就会有多次的获取全量 Node 信息 然后路由更新
	if c.watchPeers {
		return []ctrl.Request{{}} // All remote changes share one full-snapshot reconcile.
	}
	return nil
}

func (c *NodeController) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if ctx.Err() == nil {
		if err := c.reconcile(ctx, req.Name); err != nil && ctx.Err() == nil {
			c.fail(err) // Do not keep serving stale network configuration on retry.
		}
	}
	return ctrl.Result{}, nil
}

func (c *NodeController) reconcile(ctx context.Context, name string) error {
	n := c.network
	// 监听到其他主机的 PodCIDR 和 address 相关字段发生变更，同步本地路由表
	if name != c.local {
		if n.configured && n.conf.IPvlanL3() {
			return c.syncRoutes(ctx)
		}
		return nil
	}

	var local core.Node
	if err := c.Get(ctx, client.ObjectKey{Name: c.local}, &local); err != nil {
		if apierrors.IsNotFound(err) {
			return fmt.Errorf("node %q not found or deleted: %w", c.local, err)
		}
		return err
	}
	cidr := local.Spec.PodCIDR

	// 通常情况 cidr == n.conf.NodeCIDR，因此下方的 switch 的两个case都不会触发。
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
		if err := n.initialize(cidr); err != nil {
			return err
		}
		if n.conf.IPvlanL3() {
			if err := c.syncRoutes(ctx); err != nil {
				return err
			}
		}
		if c.startPolicy != nil {
			// 触发一次 policyController 的 reconcile
			c.startPolicy(n.conf)
			return nil // The policy-ready event rechecks local state before publishing.
		}
	}
	if n.published {
		return nil
	}
	// 如果 policy 一直没有 ready ，那就阻塞在这，直到 policyReady之后才会调用 n.publish
	if c.policyReady != nil {
		select {
		case <-c.policyReady:
			// Re-read the peers in case a remote event is still queued.
			if err := c.syncRoutes(ctx); err != nil {
				return err
			}
		default:
			return nil
		}
	}
	if ctx.Err() != nil {
		return nil
	}
	// 发布子网 cni插件和配置文件
	return n.publish()
}

func (c *NodeController) syncRoutes(ctx context.Context) error {
	var nodes core.NodeList
	// unsafeDisableDeepCopy 表示拿到对象的指针而不是深拷贝后的对象
	if err := c.List(ctx, &nodes, client.UnsafeDisableDeepCopy); err != nil {
		return err
	}
	return c.syncHostGWRoutes(c.network.conf, hostGWPeers(c.local, nodes.Items))
}

func hostGWPeers(local string, nodes []core.Node) []datapath.HostGWPeer {
	var peers []datapath.HostGWPeer
	for _, node := range nodes {
		if node.Name == local || node.Spec.PodCIDR == "" {
			continue
		}
		for _, addr := range node.Status.Addresses {
			if ip := net.ParseIP(addr.Address).To4(); addr.Type == core.NodeInternalIP && ip != nil {
				peers = append(peers, datapath.HostGWPeer{CIDR: node.Spec.PodCIDR, IP: ip})
				break
			}
		}
	}
	return peers
}
