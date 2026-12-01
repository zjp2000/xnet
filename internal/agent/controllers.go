package agent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"time"

	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/client-go/kubernetes"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/zjp2000/xnet/internal/datapath"
	"github.com/zjp2000/xnet/internal/kube"
	"github.com/zjp2000/xnet/internal/policy"
)

func runControllers(ctx context.Context, kubeconfig string, network *nodeNetwork) error {
	restConfig, err := kube.RESTConfig(kubeconfig)
	if err != nil {
		return err
	}
	kubeClient, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return fmt.Errorf("create Kubernetes client: %w", err)
	}
	// 从 configmap: kube-system/kubeadm-config 获取 clusterPodCIDR , serviceCIDR
	cluster, err := kube.GetClusterCIDR(ctx, kubeClient)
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

	ctx, fail := context.WithCancelCause(ctx)
	defer fail(nil)
	restConfig.Wrap(func(next http.RoundTripper) http.RoundTripper {
		return nodeAuthTransport{next, fail}
	})

	cacheOpts := cache.Options{ReaderFailOnMissingInformer: true}
	if !network.conf.IPvlanL3() {
		cacheOpts.ByObject = map[client.Object]cache.ByObject{
			&core.Node{}: {Field: fields.OneTermEqualSelector("metadata.name", nodeName)},
		}
	}
	mgr, err := ctrl.NewManager(restConfig, ctrl.Options{
		Cache:                   cacheOpts,
		Metrics:                 server.Options{BindAddress: "0"},
		Controller:              config.Controller{SkipNameValidation: new(true)}, // Names need not be reserved globally without metrics.
		GracefulShutdownTimeout: new(-time.Second),                                // Finish controller writes before host cleanup.
	})
	if err != nil {
		return err
	}

	if err := setupControllers(mgr, nodeName, network, fail); err != nil {
		return err
	}

	err = mgr.Start(ctx)
	if cause := context.Cause(ctx); cause != nil && !errors.Is(cause, context.Canceled) {
		return cause
	}
	return err
}

func setupControllers(mgr ctrl.Manager, nodeName string, network *nodeNetwork, fail context.CancelCauseFunc) error {
	nodes := &nodeController{
		Reader: mgr.GetCache(), local: nodeName, network: network,
		watchPeers: network.conf.IPvlanL3(), syncHostGWRoutes: datapath.SyncHostGWRoutes, fail: fail,
	}
	localEvent := event.GenericEvent{Object: &core.Node{ObjectMeta: metav1.ObjectMeta{Name: nodeName}}}
	localEvents := make(chan event.GenericEvent, 1)
	localEvents <- localEvent // Check for the local Node even if the initial List is empty.
	if network.conf.PolicyDir != "" {
		ready := make(chan struct{})
		startPolicy, err := policy.SetupWithManager(mgr, nodeName, func() {
			close(ready)
			select {
			case localEvents <- localEvent:
			default: // Already queued.
			}
		}, fail)
		if err != nil {
			return err
		}
		nodes.startPolicy, nodes.policyReady = startPolicy, ready
		// The policy caches may block startup; do not serve an old subnet meanwhile.
		if err := removeFile(network.subnetFile); err != nil {
			return err
		}
	}

	return nodes.setupWithManager(mgr, localEvents)
}
