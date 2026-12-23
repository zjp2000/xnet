package agent

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
	"k8s.io/klog/v2"

	"github.com/zjp2000/xnet/internal/datapath"
	"github.com/zjp2000/xnet/internal/subnet"
)

// NodeNetwork owns the local datapath and the published CNI files.
type NodeNetwork struct {
	conf                      subnet.Config
	subnetFile                string
	cni                       *cniPaths // nil disables CNI installation
	configured, routesManaged bool
	published                 bool

	xnetInstalled, subnetPublished, configInstalled bool
}

func NewNodeNetwork(conf subnet.Config, subnetFile string, installCNI bool) *NodeNetwork {
	n := &NodeNetwork{conf: conf, subnetFile: subnetFile}
	if installCNI {
		n.cni = &cniPaths{
			xnetSource: "/bin/xnet",
			pluginDir:  "/opt/xnet/cni",
			binDir:     "/opt/cni/bin",
			configSrc:  "/etc/xnet/cni-conf.json",
			configDst:  "/etc/cni/net.d/10-xnet.conflist",
		}
	}
	return n
}

// RunStandalone configures networking from explicit CIDRs without contacting Kubernetes.
func (n *NodeNetwork) RunStandalone(ctx context.Context, nodeCIDR string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err := n.prepareCNI(ctx); err != nil {
		return err
	}
	if err := n.initialize(nodeCIDR); err != nil {
		return err
	}
	if err := datapath.SyncHostGWRoutes(n.conf, nil); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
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

// Publish the conflist last so CNI can use the prepared plugins and subnet.
func (n *NodeNetwork) publish() error {
	conf := n.conf
	if err := subnet.WriteConf(n.subnetFile, conf); err != nil {
		return fmt.Errorf("publish subnet file %q: %w", n.subnetFile, err)
	}
	n.subnetPublished = true
	if err := n.publishCNIConfig(); err != nil {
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
	if n.configInstalled {
		err = removePublishedFile(n.cni.configDst, &n.configInstalled)
	}
	if n.subnetPublished {
		err = errors.Join(err, removePublishedFile(n.subnetFile, &n.subnetPublished))
	}
	if n.configured {
		err = errors.Join(err, datapath.Clean())
	}
	if n.routesManaged {
		err = errors.Join(err, datapath.CleanHostGWRoutes())
	}
	if n.xnetInstalled {
		err = errors.Join(err, removePublishedFile(n.cni.xnetTarget(), &n.xnetInstalled))
	}
	n.published = false
	return err
}

func removePublishedFile(path string, published *bool) error {
	if err := removeFile(path); err != nil {
		return err
	}
	*published = false
	return nil
}

func removeFile(path string) error {
	// Unlink refuses directories, even when an invalid file path names an empty one.
	if err := unix.Unlink(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return &os.PathError{Op: "unlink", Path: path, Err: err}
	}
	return nil
}
