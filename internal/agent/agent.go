// Modified for XNet.

package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
	"k8s.io/klog/v2"

	"github.com/zjp2000/xnet/internal/datapath"
	"github.com/zjp2000/xnet/internal/subnet"
)

// NodeNetwork owns the local datapath and the published CNI files.
type NodeNetwork struct {
	conf       subnet.Config
	subnetFile string
	// configured 宿主机 xnet 设备  主机 snat 相关的 iptablse 规则是否配置好
	// routesManaged 表示路由是否配置好
	configured, routesManaged bool
	// installed 的文件是否发布成功
	published bool

	// 保存 /etc/cni/net.d/*.conf 和 /opt/cni/bin/xnet
	installed []string
}

func NewNodeNetwork(conf subnet.Config, subnetFile string) *NodeNetwork {
	return &NodeNetwork{conf: conf, subnetFile: subnetFile}
}

// RunStandalone configures networking from explicit CIDRs without contacting Kubernetes.
func (n *NodeNetwork) RunStandalone(ctx context.Context, nodeCIDR string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err := n.initialize(nodeCIDR); err != nil {
		return err
	}
	if err := datapath.SyncHostGWRoutes(n.conf, nil); err != nil {
		return err
	}
	if err := n.publish(); err != nil {
		return err
	}
	<-ctx.Done()
	return nil
}

// initialize 配置
func (n *NodeNetwork) initialize(nodeCIDR string) error {
	n.conf.NodeCIDR = nodeCIDR
	_, _, nodeAddr, err := subnet.NetworkInfo(&n.conf)
	if err != nil {
		return err
	}
	if _, err := subnet.ParseIPv4CIDR("serviceCIDR", n.conf.ServiceCIDR); err != nil {
		return err
	}
	// Withdraw old configuration before touching the datapath so new ADDs cannot use it.
	if err := removeFile(n.subnetFile); err != nil {
		return err
	}
	// Check the parent before removing existing routes.
	if _, err := netlink.LinkByName(n.conf.MasterInterface); err != nil {
		return fmt.Errorf("find master device %q: %w", n.conf.MasterInterface, err)
	}
	n.routesManaged = true
	// Old host-gw routes might conflict with the new local connected route.
	if err := datapath.CleanHostGWRoutes(); err != nil {
		return err
	}
	if err := datapath.UpdateXNetDev(n.conf, nodeAddr); err != nil {
		return err
	}
	n.configured = true
	return nil
}

// 发布子网 subnet.json , 默认是 /run/xnet/subnet.json
// 安装 /etc/cni/net.d/*.conf 和 /opt/cni/bin/xnet
func (n *NodeNetwork) publish() error {
	conf := n.conf
	if err := subnet.WriteConf(n.subnetFile, conf); err != nil {
		return fmt.Errorf("publish subnet file %q: %w", n.subnetFile, err)
	}
	installed, err := installFiles()
	n.installed = installed
	if err != nil {
		return err
	}
	n.published = true
	klog.InfoS("Published subnet configuration",
		"subnetFile", n.subnetFile, "podCIDR", conf.PodCIDR,
		"serviceCIDR", conf.ServiceCIDR, "nodeCIDR", conf.NodeCIDR,
		"masterInterface", conf.MasterInterface)
	return nil
}

// Cleanup removes host state after the controllers have stopped.
func (n *NodeNetwork) Cleanup() (err error) {
	if n.configured {
		err = errors.Join(removeFile(n.subnetFile), datapath.Clean())
	}
	if n.routesManaged {
		err = errors.Join(err, datapath.CleanHostGWRoutes())
	}
	for _, path := range n.installed {
		err = errors.Join(err, removeFile(path))
	}
	return err
}

// 准备 /etc/cni/net.d/ *.conf 和 /opt/cni/bin/xnet 两个文件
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
