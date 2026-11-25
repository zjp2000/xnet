// Modified for XNet.

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"golang.org/x/sys/unix"
	"k8s.io/klog/v2"

	"github.com/zjp2000/xnet/internal/datapath"
	"github.com/zjp2000/xnet/internal/kube"
	"github.com/zjp2000/xnet/internal/subnet"
)

func run(ctx context.Context, opts options) (err error) {
	if err := opts.validateAndDefault(); err != nil {
		return err
	}
	conf := opts.config

	var configured bool
	var installed []string
	defer func() {
		if errors.Is(err, context.Canceled) {
			err = nil
		}
		if configured {
			err = errors.Join(err, removeFile(opts.subnetFile), datapath.Clean())
		}
		for _, path := range installed {
			err = errors.Join(err, removeFile(path))
		}
	}()

	// 显式配置和 Kubernetes 事件共用同一套节点网络配置流程。
	apply := func(nodeCIDR string) error {
		if ctx.Err() != nil || nodeCIDR == conf.NodeCIDR {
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
		// 重建前撤下旧子网文件，避免新的 ADD 按旧配置接入。
		if err := removeFile(opts.subnetFile); err != nil {
			return err
		}
		if err := datapath.UpdateXNetDev(conf, nodeAddr, serviceNet); err != nil {
			return err
		}
		// 即使发布文件失败，已配置的数据面也需要在退出时清理。
		firstApply := !configured
		configured = true
		if err := subnet.WriteConf(opts.subnetFile, conf); err != nil {
			return fmt.Errorf("publish subnet file %q: %w", opts.subnetFile, err)
		}
		// 先发布子网文件，再安装 CNI 文件；后续 CIDR 变化无需重装。
		if firstApply {
			installed, err = installFiles()
			if err != nil {
				return err
			}
		}
		klog.InfoS("Published subnet configuration",
			"subnetFile", opts.subnetFile, "podCIDR", conf.PodCIDR,
			"serviceCIDR", conf.ServiceCIDR, "nodeCIDR", conf.NodeCIDR,
			"cniType", conf.Master.Type, "master", conf.Master.Master, "mode", conf.Master.Mode)
		return nil
	}

	if conf.PodCIDR != "" {
		if err := apply(opts.requestedNodeCIDR); err != nil {
			return err
		}
		<-ctx.Done()
		return nil
	}

	client, err := kube.GetClientSet(opts.kubeconfig)
	if err != nil {
		return fmt.Errorf("create Kubernetes client: %w", err)
	}
	cluster, err := kube.GetClusterCIDR(ctx, client)
	if err != nil {
		return err
	}
	conf.PodCIDR, conf.ServiceCIDR = cluster.Networking.PodSubnet, cluster.Networking.ServiceSubnet

	nodeName, err := os.Hostname()
	if err != nil {
		return fmt.Errorf("read node hostname: %w", err)
	}
	return kube.WatchNodeCIDR(ctx, client, nodeName, apply)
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
