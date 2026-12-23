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

	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"

	"github.com/zjp2000/xnet/internal/agent"
	"github.com/zjp2000/xnet/internal/kube"
	"github.com/zjp2000/xnet/internal/policy"
	"github.com/zjp2000/xnet/internal/subnet"
)

func main() {
	opts, err := parseOptions(os.Args[1:])
	if err == flag.ErrHelp {
		return
	}
	if err != nil {
		klog.ErrorS(err, "Invalid XNet startup options")
		os.Exit(2)
	}

	defer klog.Flush()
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
	if opts.Standalone() {
		network = agent.NewNodeNetwork(opts.Config, opts.SubnetFile, opts.InstallCNI)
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

	network = agent.NewNodeNetwork(opts.Config, opts.SubnetFile, opts.InstallCNI)
	nodes := agent.NewNodeController(nodeName, network)
	if opts.Config.PolicyDir == "" {
		err = nodes.Run(ctx, kubeClient, nil)
	} else {
		err = runWithPolicy(ctx, kubeClient, nodes, nodeName, fail)
	}
	if cause := context.Cause(ctx); cause != nil && !errors.Is(cause, context.Canceled) {
		return cause
	}
	return err
}

func runWithPolicy(ctx context.Context, kubeClient kubernetes.Interface, nodes *agent.NodeController, nodeName string, fail context.CancelCauseFunc) error {
	activate := make(chan subnet.Config, 1)
	nodesDone := make(chan struct{})
	go func() {
		defer close(nodesDone)
		if err := nodes.Run(ctx, kubeClient, func(conf subnet.Config) { activate <- conf }); err != nil {
			fail(err)
		}
	}()
	err := policy.Run(ctx, kubeClient, nodeName, activate, nodes.MarkPolicyReady)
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
