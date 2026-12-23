package agent

import (
	"context"
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"

	"github.com/zjp2000/xnet/internal/datapath"
	"github.com/zjp2000/xnet/internal/subnet"
)

// NodeNetwork owns local networking and the files published to CNI.
type NodeNetwork struct {
	conf                                       subnet.Config
	subnetFile                                 string
	cni                                        *CNIInstaller
	configured, routesManaged, subnetPublished bool
}

func NewNodeNetwork(conf subnet.Config, subnetFile string, installCNI bool) *NodeNetwork {
	n := &NodeNetwork{conf: conf, subnetFile: subnetFile}
	if installCNI {
		n.cni = &CNIInstaller{xnetSource: "/bin/xnet", pluginDir: "/opt/xnet/cni", binDir: "/opt/cni/bin", configSrc: "/etc/xnet/cni-conf.json", configDst: "/etc/cni/net.d/10-xnet.conflist"}
	}
	return n
}

func (n *NodeNetwork) initialize(ctx context.Context, nodeCIDR string) error {
	n.conf.NodeCIDR = nodeCIDR
	_, _, nodeAddr, err := subnet.NetworkInfo(&n.conf)
	if err != nil {
		return err
	}
	if _, err := subnet.ParseIPv4CIDR("serviceCIDR", n.conf.ServiceCIDR); err != nil {
		return err
	}
	if err := removeFile(n.subnetFile); err != nil {
		return err
	}
	n.routesManaged, err = datapath.UpdateXNetDev(ctx, n.conf, nodeAddr)
	if err != nil {
		return err
	}
	n.configured = true
	return nil
}

func (n *NodeNetwork) publishSubnet() error {
	if err := subnet.WriteConf(n.subnetFile, n.conf); err != nil {
		return fmt.Errorf("publish subnet file %q: %w", n.subnetFile, err)
	}
	n.subnetPublished = true
	return nil
}

func (n *NodeNetwork) publishCNIConfig() error {
	if n.cni == nil {
		return nil
	}
	return n.cni.Publish()
}

func (n *NodeNetwork) Cleanup() (err error) {
	if n.cni != nil {
		err = errors.Join(err, n.cni.CleanupConfig())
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
	if n.cni != nil {
		err = errors.Join(err, n.cni.CleanupBinary())
	}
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
