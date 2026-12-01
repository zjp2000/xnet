package agent

import (
	"fmt"
	"net"
	"path/filepath"

	"k8s.io/client-go/util/homedir"
	"k8s.io/klog/v2"

	"github.com/zjp2000/xnet/internal/datapath"
	"github.com/zjp2000/xnet/internal/subnet"
)

// Options configures the node agent.
type Options struct {
	Config            subnet.Config
	Kubeconfig        string
	SubnetFile        string
	RequestedNodeCIDR string
	NetworkPolicy     bool
}

// ValidateAndDefault checks the options and fills in missing defaults.
func (opts *Options) ValidateAndDefault() error {
	conf := &opts.Config
	if conf.PodCIDR != "" && (conf.ServiceCIDR == "" || opts.RequestedNodeCIDR == "") {
		return fmt.Errorf("user-defined pod network requires ServiceCIDR and NodeCIDR")
	}
	if opts.Kubeconfig == "" {
		opts.Kubeconfig = filepath.Join(homedir.HomeDir(), ".kube", "config")
	}
	if opts.NetworkPolicy {
		if conf.PodCIDR != "" {
			return fmt.Errorf("NetworkPolicy requires Kubernetes configuration, not explicit CIDRs")
		}
		path, err := filepath.Abs(opts.SubnetFile)
		if err != nil {
			return err
		}
		conf.PolicyDir = path + ".policy"
	}
	if err := conf.ValidateMode(); err != nil {
		return err
	}

	if conf.Master.Master == "" {
		master, err := datapath.GetDefaultGatewayInterface()
		if err != nil {
			return fmt.Errorf("must specify master interface, use 'stick-cni-master'")
		}
		conf.Master.Master = master
		klog.InfoS("Using default gateway interface as CNI master", "master", master)
	}

	if conf.DefaultNeighMac != "" {
		if _, err := net.ParseMAC(conf.DefaultNeighMac); err != nil {
			return fmt.Errorf("parse MAC address failed, check 'ipvlan-neigh-mac'")
		}
	}
	return nil
}
