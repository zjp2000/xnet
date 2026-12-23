package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"k8s.io/klog/v2"

	"github.com/zjp2000/xnet/internal/datapath"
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
	var policyErr <-chan error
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

	if opts.standalone {
		if opts.InstallCNI {
			if err := removeFile(opts.SubnetFile); err != nil {
				return err
			}
		}
		if err := network.prepareCNI(ctx); err != nil {
			return err
		}
		if err := network.initialize(opts.NodeCIDR); err != nil {
			return err
		}
		if err := datapath.SyncHostGWRoutes(network.conf, nil); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := network.publishContext(ctx); err != nil {
			return err
		}
		<-ctx.Done()
		return context.Cause(ctx)
	}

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
		failure := make(chan error, 1)
		conf := network.conf
		go func() {
			defer close(exited)
			err := policy.Run(ctx, client, nodeName, conf, readyCh)
			if err == nil && ctx.Err() == nil {
				err = errors.New("NetworkPolicy controller stopped unexpectedly")
			}
			if err != nil && ctx.Err() == nil {
				cancel(err)
			}
			failure <- err
		}()
		ready, policyExited, policyErr = readyCh, exited, failure
	}

	if ready == nil {
		if err := nodes.checkLocal(); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := network.publishContext(ctx); err != nil {
			return err
		}
	}
	return runLoop(ctx, nodes, network, ready, policyErr)
}

func (n *NodeNetwork) publish() error { return n.publishContext(context.Background()) }

func (n *NodeNetwork) publishContext(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := n.publishSubnet(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := n.publishCNIConfig(); err != nil {
		return err
	}
	klog.InfoS("Published subnet configuration", "subnetFile", n.subnetFile, "podCIDR", n.conf.PodCIDR, "serviceCIDR", n.conf.ServiceCIDR, "nodeCIDR", n.conf.NodeCIDR, "masterInterface", n.conf.MasterInterface)
	return nil
}

func runLoop(ctx context.Context, nodes *NodeController, network *NodeNetwork, ready <-chan struct{}, policyErr <-chan error) error {
	return runLoopWithIntervals(ctx, nodes, network, ready, policyErr, 30*time.Second, 5*time.Second)
}

func runLoopWithIntervals(ctx context.Context, nodes *NodeController, network *NodeNetwork, ready <-chan struct{}, policyErr <-chan error, period, retryDelay time.Duration) error {
	periodic := time.NewTicker(period)
	defer periodic.Stop()
	var retry *time.Timer
	var retryC <-chan time.Time
	defer func() {
		if retry != nil {
			retry.Stop()
		}
	}()
	var lastRouteErr string
	scheduleRetry := func() {
		if retry == nil {
			retry = time.NewTimer(retryDelay)
			retryC = retry.C
		}
	}
	stopRetry := func() {
		if retry != nil {
			if !retry.Stop() {
				select {
				case <-retry.C:
				default:
				}
			}
			retry = nil
			retryC = nil
		}
	}
	published := network.subnetPublished
	reconcile := func() error {
		if err := nodes.checkLocal(); err != nil {
			return err
		}
		if err := nodes.SyncRoutes(); err != nil {
			if err.Error() != lastRouteErr {
				klog.ErrorS(err, "Host-gw route reconciliation failed")
				lastRouteErr = err.Error()
			}
			scheduleRetry()
			return nil
		}
		lastRouteErr = ""
		stopRetry()
		if !published && ready == nil {
			if err := network.publishContext(ctx); err != nil {
				return err
			}
			published = true
		}
		return nil
	}
	for {
		select {
		case <-ctx.Done():
			if cause := context.Cause(ctx); cause != nil {
				return cause
			}
			return ctx.Err()
		case err := <-policyErr:
			if err != nil && ctx.Err() == nil {
				return err
			}
			policyErr = nil
		case <-ready:
			ready = nil
			if err := reconcile(); err != nil {
				return err
			}
		case <-nodes.wake:
			if err := reconcile(); err != nil {
				return err
			}
		case <-periodic.C:
			if err := reconcile(); err != nil {
				return err
			}
		case <-retryC:
			retry, retryC = nil, nil
			if err := reconcile(); err != nil {
				return err
			}
		}
	}
}
