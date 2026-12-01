package agent

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strings"

	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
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

// A watch-list authorization failure can be swallowed by the reflector's fallback to List.
type nodeAuthTransport struct {
	http.RoundTripper
	fail context.CancelCauseFunc
}

func (t nodeAuthTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.RoundTripper.RoundTrip(req)
	if err == nil && req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/api/v1/nodes") &&
		(resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) {
		verb := "list"
		if req.URL.Query().Get("watch") == "true" {
			verb = "watch"
		}
		t.fail(fmt.Errorf("%s nodes: HTTP %d", verb, resp.StatusCode))
	}
	return resp, err
}

type nodeController struct {
	client.Reader
	local            string
	network          *nodeNetwork
	watchPeers       bool
	syncHostGWRoutes func(subnet.Config, []datapath.HostGWPeer) error
	startPolicy      func(subnet.Config)
	policyReady      <-chan struct{}
	fail             context.CancelCauseFunc
}

func (c *nodeController) setupWithManager(mgr ctrl.Manager, localEvents <-chan event.GenericEvent) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("xnet-node").
		Watches(&core.Node{}, handler.EnqueueRequestsFromMapFunc(c.requests), builder.WithPredicates(predicate.Funcs{
			UpdateFunc: func(e event.UpdateEvent) bool {
				old, next := e.ObjectOld.(*core.Node), e.ObjectNew.(*core.Node)
				return old.UID != next.UID || old.Spec.PodCIDR != next.Spec.PodCIDR ||
					(next.Name != c.local && !slices.Equal(old.Status.Addresses, next.Status.Addresses))
			},
		})).
		WatchesRawSource(source.Channel(localEvents, &handler.EnqueueRequestForObject{})).
		Complete(c)
}

func (c *nodeController) requests(_ context.Context, obj client.Object) []ctrl.Request {
	if obj.GetName() == c.local {
		return []ctrl.Request{{NamespacedName: client.ObjectKey{Name: c.local}}}
	}
	if c.watchPeers {
		return []ctrl.Request{{}} // All remote changes share one full-snapshot reconcile.
	}
	return nil
}

func (c *nodeController) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if ctx.Err() == nil {
		if err := c.reconcile(ctx, req.Name); err != nil && ctx.Err() == nil {
			c.fail(err) // Do not keep serving stale network configuration on retry.
		}
	}
	return ctrl.Result{}, nil
}

func (c *nodeController) reconcile(ctx context.Context, name string) error {
	n := c.network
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
			c.startPolicy(n.conf)
			return nil // The policy-ready event rechecks local state before publishing.
		}
	}
	if n.published {
		return nil
	}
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
	return n.publish()
}

func (c *nodeController) syncRoutes(ctx context.Context) error {
	var nodes core.NodeList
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
