package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"k8s.io/klog/v2"

	"github.com/zjp2000/xnet/internal/kube"
	"github.com/zjp2000/xnet/internal/policy"
)

// Run owns startup, policy readiness, route repair, publication, and cleanup.
func Run(parent context.Context, opts Options) (err error) {
	if err := opts.ValidateAndDefault(); err != nil {
		return err
	}
	ctx, cancel := context.WithCancelCause(parent)
	network := NewNodeNetwork(opts.Config(), opts.SubnetFile, opts.InstallCNI)
	var nodes *NodeController
	var policyExited <-chan struct{}
	defer func() {
		cancel(context.Canceled)
		if nodes != nil && nodes.done != nil {
			<-nodes.done
		}
		if policyExited != nil {
			<-policyExited
		}
		if parent.Err() != nil && context.Cause(ctx) == context.Canceled && errors.Is(err, context.Canceled) {
			err = nil
		}
		err = errors.Join(err, network.Cleanup())
	}()

	client, err := kube.NewClient(opts.Kubeconfig, cancel)
	if err != nil {
		return err
	}
	cluster, err := kube.GetClusterCIDR(ctx, client)
	if err != nil {
		return err
	}
	network.conf.PodCIDR, network.conf.ServiceCIDR = cluster.Networking.PodSubnet, cluster.Networking.ServiceSubnet
	nodeName := os.Getenv("NODE_NAME")
	if nodeName == "" {
		nodeName, err = os.Hostname()
		if err != nil {
			return fmt.Errorf("read node hostname: %w", err)
		}
	}
	if opts.NetworkPolicy || opts.InstallCNI {
		if err := removeFile(opts.SubnetFile); err != nil {
			return err
		}
	}
	if err := network.prepareCNI(ctx); err != nil {
		return err
	}
	nodes = NewNodeController(nodeName, network)
	if err := nodes.Start(ctx, client); err != nil {
		return err
	}
	if err := nodes.Initialize(ctx); err != nil {
		return err
	}
	if err := nodes.SyncRoutes(); err != nil {
		return err
	}

	var ready <-chan struct{}
	if opts.NetworkPolicy {
		readyCh := make(chan struct{})
		exited := make(chan struct{})
		conf := network.conf
		go func() {
			defer close(exited)
			err := policy.Run(ctx, client, nodeName, conf, readyCh)
			if ctx.Err() != nil {
				return
			}
			if err == nil {
				err = errors.New("NetworkPolicy controller stopped unexpectedly")
			}
			cancel(err)
		}()
		ready, policyExited = readyCh, exited
	}

	if ready == nil {
		if err := nodes.checkLocal(); err != nil {
			return err
		}
		if err := context.Cause(ctx); err != nil {
			return err
		}
		if err := network.publishContext(ctx); err != nil {
			return err
		}
	}
	return runLoop(ctx, nodes, network, ready)
}

func (n *NodeNetwork) publish() error { return n.publishContext(context.Background()) }

func (n *NodeNetwork) publishContext(ctx context.Context) error {
	if err := context.Cause(ctx); err != nil {
		return err
	}
	if err := n.publishSubnet(); err != nil {
		return err
	}
	if err := context.Cause(ctx); err != nil {
		return err
	}
	if err := n.publishCNIConfig(); err != nil {
		return err
	}
	klog.InfoS("Published subnet configuration", "subnetFile", n.subnetFile, "podCIDR", n.conf.PodCIDR, "serviceCIDR", n.conf.ServiceCIDR, "nodeCIDR", n.conf.NodeCIDR, "masterInterface", n.conf.MasterInterface)
	return nil
}

func runLoop(ctx context.Context, nodes *NodeController, network *NodeNetwork, ready <-chan struct{}) error {
	return runLoopWithIntervals(ctx, nodes, network, ready, 30*time.Second, 5*time.Second)
}

func runLoopWithIntervals(ctx context.Context, nodes *NodeController, network *NodeNetwork, ready <-chan struct{}, period, retryDelay time.Duration) error {
	periodic := time.NewTicker(period)
	defer periodic.Stop()
	var retryC <-chan time.Time
	var lastRouteErr string
	for {
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-ready:
			ready = nil
		case <-nodes.wake:
		case <-periodic.C:
		case <-retryC:
			retryC = nil
		}

		if err := context.Cause(ctx); err != nil {
			return err
		}
		if err := nodes.SyncRoutes(); err != nil {
			if _, fatal := errors.AsType[localNodeStateError](err); fatal {
				return err
			}
			if err.Error() != lastRouteErr {
				klog.ErrorS(err, "Host-gw route reconciliation failed")
				lastRouteErr = err.Error()
			}
			if retryC == nil {
				retryC = time.After(retryDelay)
			}
			continue
		}
		lastRouteErr = ""
		retryC = nil
		if ready == nil && !network.subnetPublished {
			if err := network.publishContext(ctx); err != nil {
				return err
			}
		}
	}
}
