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
	"strings"
	"syscall"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/zjp2000/xnet/internal/agent"
	"github.com/zjp2000/xnet/internal/kube"
	"github.com/zjp2000/xnet/internal/policy"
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

func run(ctx context.Context, opts agent.Options) (err error) {
	if err := opts.ValidateAndDefault(); err != nil {
		return err
	}
	var network *agent.NodeNetwork
	defer func() {
		if errors.Is(err, context.Canceled) {
			err = nil
		}
		if network != nil {
			err = errors.Join(err, network.Cleanup())
		}
	}()

	// PodCIDR 通过命令行传入而不是从 kubernetes 获取的情况。
	if opts.Config.PodCIDR != "" {
		network = agent.NewNodeNetwork(opts.Config, opts.SubnetFile)
		return network.RunStandalone(ctx, opts.RequestedNodeCIDR)
	}

	restConfig, err := kube.RESTConfig(opts.Kubeconfig)
	if err != nil {
		return err
	}
	ctx, fail := context.WithCancelCause(ctx)
	defer fail(nil)
	restConfig.Wrap(func(next http.RoundTripper) http.RoundTripper {
		return nodeAuthTransport{next, fail}
	})
	kubeClient, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return fmt.Errorf("create Kubernetes client: %w", err)
	}
	cluster, err := kube.GetClusterCIDR(ctx, kubeClient)
	if err != nil {
		return err
	}
	opts.Config.PodCIDR, opts.Config.ServiceCIDR = cluster.Networking.PodSubnet, cluster.Networking.ServiceSubnet

	nodeName := os.Getenv("NODE_NAME")
	if nodeName == "" {
		nodeName, err = os.Hostname()
		if err != nil {
			return fmt.Errorf("read node hostname: %w", err)
		}
	}

	network = agent.NewNodeNetwork(opts.Config, opts.SubnetFile)
	nodes := agent.NewNodeController(nodeName, network)
	if opts.Config.PolicyDir == "" {
		err = nodes.Run(ctx, kubeClient, nil)
	} else {
		err = runWithPolicy(ctx, restConfig, kubeClient, nodes, nodeName, fail)
	}
	if cause := context.Cause(ctx); cause != nil && !errors.Is(cause, context.Canceled) {
		return cause
	}
	return err
}

func runWithPolicy(ctx context.Context, restConfig *rest.Config, kubeClient kubernetes.Interface, nodes *agent.NodeController, nodeName string, fail context.CancelCauseFunc) error {
	mgr, err := ctrl.NewManager(restConfig, ctrl.Options{
		Cache:                   cache.Options{ReaderFailOnMissingInformer: true},
		Metrics:                 server.Options{BindAddress: "0"},
		Controller:              config.Controller{SkipNameValidation: new(true)}, // Names need not be reserved globally without metrics.
		GracefulShutdownTimeout: new(-time.Second),                                // Finish controller writes before host cleanup.
	})
	if err != nil {
		return err
	}
	startPolicy, err := policy.SetupWithManager(mgr, nodeName, nodes.MarkPolicyReady, fail)
	if err != nil {
		return err
	}
	nodesDone := make(chan struct{})
	go func() {
		defer close(nodesDone)
		if err := nodes.Run(ctx, kubeClient, startPolicy); err != nil {
			fail(err)
		}
	}()
	err = mgr.Start(ctx)
	fail(err)
	<-nodesDone
	return err
}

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
