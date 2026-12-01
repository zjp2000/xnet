// Modified for XNet.

package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"

	"golang.org/x/sys/unix"
	apiv1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"

	"github.com/zjp2000/xnet/internal/datapath"
	"github.com/zjp2000/xnet/internal/kube"
	"github.com/zjp2000/xnet/internal/policy"
	"github.com/zjp2000/xnet/internal/subnet"
)

func run(ctx context.Context, opts options) (err error) {
	if err := opts.validateAndDefault(); err != nil {
		return err
	}
	conf := opts.config

	var configured, routesManaged bool
	var installed []string
	var client kubernetes.Interface
	var nodeName string
	var stopPolicy func()
	defer func() {
		if stopPolicy != nil {
			stopPolicy()
		}
		if errors.Is(err, context.Canceled) {
			err = nil
		}
		if configured {
			err = errors.Join(err, removeFile(opts.subnetFile), datapath.Clean())
		}
		if routesManaged {
			err = errors.Join(err, datapath.CleanHostGWRoutes())
		}
		for _, path := range installed {
			err = errors.Join(err, removeFile(path))
		}
	}()

	// 显式配置和 Kubernetes 事件共用同一套节点网络配置流程。
	apply := func(nodeCIDR string, peers []datapath.HostGWPeer) error {
		if ctx.Err() != nil {
			return nil
		}
		if configured {
			return syncConfiguredNode(conf, nodeCIDR, peers)
		}
		if nodeCIDR == "" {
			if conf.IPvlanL3() {
				// 等待 controller-manager 分配 PodCIDR，不保留上一次运行留下的配置。
				return removeFile(opts.subnetFile)
			}
			return nil
		}
		conf.NodeCIDR = nodeCIDR
		_, _, nodeAddr, _, _, err := subnet.NetworkInfo(&conf)
		if err != nil {
			return err
		}
		serviceNet, err := subnet.ParseIPv4CIDR("serviceCIDR", conf.ServiceCIDR)
		if err != nil {
			return err
		}
		// 初始化前撤下旧子网文件，避免新的 ADD 按上一次运行的配置接入。
		if err := removeFile(opts.subnetFile); err != nil {
			return err
		}
		if conf.IPvlanL3() {
			routesManaged = true
			// 清理上一次运行残留的路由，以免与本节点直连网段冲突。
			if err := datapath.CleanHostGWRoutes(); err != nil {
				return err
			}
		}
		if err := datapath.UpdateXNetDev(conf, nodeAddr, serviceNet); err != nil {
			return err
		}
		// 即使发布文件失败，已配置的数据面也需要在退出时清理。
		configured = true
		if conf.IPvlanL3() {
			if err := datapath.SyncHostGWRoutes(conf, peers); err != nil {
				return err
			}
		}
		if conf.PolicyDir != "" {
			stopPolicy, err = policy.Start(ctx, client, nodeName, conf)
			if err != nil {
				return err
			}
		}
		if err := subnet.WriteConf(opts.subnetFile, conf); err != nil {
			return fmt.Errorf("publish subnet file %q: %w", opts.subnetFile, err)
		}
		// 先发布子网文件，再安装 CNI 文件。
		installed, err = installFiles()
		if err != nil {
			return err
		}
		klog.InfoS("Published subnet configuration",
			"subnetFile", opts.subnetFile, "podCIDR", conf.PodCIDR,
			"serviceCIDR", conf.ServiceCIDR, "nodeCIDR", conf.NodeCIDR,
			"cniType", conf.Master.Type, "master", conf.Master.Master, "mode", conf.Master.Mode)
		return nil
	}

	if conf.PodCIDR != "" {
		if err := apply(opts.requestedNodeCIDR, nil); err != nil {
			return err
		}
		<-ctx.Done()
		return nil
	}

	client, err = kube.GetClientSet(opts.kubeconfig)
	if err != nil {
		return fmt.Errorf("create Kubernetes client: %w", err)
	}
	cluster, err := kube.GetClusterCIDR(ctx, client)
	if err != nil {
		return err
	}
	conf.PodCIDR, conf.ServiceCIDR = cluster.Networking.PodSubnet, cluster.Networking.ServiceSubnet

	nodeName = os.Getenv("NODE_NAME")
	if nodeName == "" {
		nodeName, err = os.Hostname()
		if err != nil {
			return fmt.Errorf("read node hostname: %w", err)
		}
	}
	if !conf.IPvlanL3() {
		return kube.WatchNodeCIDR(ctx, client, nodeName, func(cidr string) error { return apply(cidr, nil) })
	}
	return kube.WatchNodes(ctx, client, func(nodes []*apiv1.Node) error {
		cidr, peers, err := nodeNetworks(nodeName, nodes)
		if err != nil {
			return err
		}
		return apply(cidr, peers)
	})
}

func syncConfiguredNode(conf subnet.Config, nodeCIDR string, peers []datapath.HostGWPeer) error {
	if nodeCIDR == "" {
		return errors.New("local node lost its PodCIDR")
	}
	if nodeCIDR != conf.NodeCIDR {
		return fmt.Errorf("local node PodCIDR changed from %q to %q; drain the node before changing its PodCIDR", conf.NodeCIDR, nodeCIDR)
	}
	if conf.IPvlanL3() {
		return datapath.SyncHostGWRoutes(conf, peers)
	}
	return nil
}

func nodeNetworks(nodeName string, nodes []*apiv1.Node) (string, []datapath.HostGWPeer, error) {
	var local *apiv1.Node
	var peers []datapath.HostGWPeer
	for _, node := range nodes {
		if node.Name == nodeName {
			local = node
			continue
		}
		if node.Spec.PodCIDR == "" {
			continue
		}
		for _, addr := range node.Status.Addresses {
			if ip := net.ParseIP(addr.Address).To4(); addr.Type == apiv1.NodeInternalIP && ip != nil {
				peers = append(peers, datapath.HostGWPeer{CIDR: node.Spec.PodCIDR, IP: ip})
				break
			}
		}
	}
	if local == nil {
		return "", nil, fmt.Errorf("node %q not found or deleted", nodeName)
	}
	return local.Spec.PodCIDR, peers, nil
}

func installFiles() ([]string, error) {
	var installed []string
	for pair := range strings.SplitSeq(os.Getenv("XNET_FILES_TO_COPY_ON_BOOT"), ",") {
		if pair == "" {
			continue
		}
		src, dst, ok := strings.Cut(pair, ":")
		if !ok || src == "" || dst == "" {
			return installed, fmt.Errorf("invalid XNET_FILES_TO_COPY_ON_BOOT entry %q", pair)
		}
		data, err := os.ReadFile(src)
		if err != nil {
			return installed, err
		}
		if err := removeFile(dst); err != nil {
			return installed, err
		}
		// 先记录目标路径，写入失败后也能清理部分写入的文件。
		installed = append(installed, dst)
		if err := os.WriteFile(dst, data, 0755); err != nil {
			return installed, err
		}
	}
	return installed, nil
}

func removeFile(path string) error {
	// Unlink refuses directories, even when an invalid file path names an empty one.
	if err := unix.Unlink(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return &os.PathError{Op: "unlink", Path: path, Err: err}
	}
	return nil
}
