// Modified for XNet.

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/zjp2000/xnet/internal/kube"
)

func main() {
	opts, err := parseOptions(os.Args[1:])
	if err == flag.ErrHelp {
		return
	}
	if err != nil {
		os.Exit(2)
	}

	defer klog.Flush()
	ctrl.SetLogger(klog.Background())
	klog.InfoS("Starting XNet agent", "version", "v0.1")

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGHUP, syscall.SIGINT, syscall.SIGTERM, syscall.SIGQUIT)
	err = run(ctx, opts)
	stop()
	if err != nil {
		klog.ErrorS(err, "XNet agent failed")
		klog.Flush()
		os.Exit(1)
	}
}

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
