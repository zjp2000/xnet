package agent

import (
	"fmt"
	"path/filepath"

	"k8s.io/client-go/util/homedir"
	"k8s.io/klog/v2"

	"github.com/zjp2000/xnet/internal/datapath"
	"github.com/zjp2000/xnet/internal/subnet"
)

// Options keeps CLI inputs separate from the resolved subnet.Config shared with CNI and policy.
type Options struct {
	PodCIDR, ServiceCIDR, NodeCIDR          string
	Kubeconfig, SubnetFile, MasterInterface string
	NetworkPolicy, InstallCNI               bool
	policyDir                               string
	standalone                              bool
}

func (opts Options) Standalone() bool {
	return opts.PodCIDR != "" && opts.ServiceCIDR != "" && opts.NodeCIDR != ""
}

func (opts *Options) ValidateAndDefault() error {
	count := 0
	for _, value := range []string{opts.PodCIDR, opts.ServiceCIDR, opts.NodeCIDR} {
		if value != "" {
			count++
		}
	}
	if count != 0 && count != 3 {
		return fmt.Errorf("pod-cidr, service-cidr, and node-cidr must be supplied together")
	}
	opts.standalone = count == 3
	if opts.standalone && opts.NetworkPolicy {
		return fmt.Errorf("NetworkPolicy requires Kubernetes configuration, not explicit CIDRs")
	}
	if opts.standalone {
		conf := opts.Config()
		if _, _, _, err := subnet.NetworkInfo(&conf); err != nil {
			return err
		}
		if _, err := subnet.ParseIPv4CIDR("serviceCIDR", conf.ServiceCIDR); err != nil {
			return err
		}
	}
	if opts.Kubeconfig == "" {
		opts.Kubeconfig = filepath.Join(homedir.HomeDir(), ".kube", "config")
	}
	if opts.NetworkPolicy {
		path, err := filepath.Abs(opts.SubnetFile)
		if err != nil {
			return err
		}
		opts.policyDir = path + ".policy"
	}
	if opts.MasterInterface == "" {
		master, err := datapath.GetDefaultGatewayInterface()
		if err != nil {
			return fmt.Errorf("must specify master interface, use 'master-interface'")
		}
		opts.MasterInterface = master
		klog.InfoS("Using default gateway interface as CNI master", "master", master)
	}
	return nil
}

func (opts Options) Config() subnet.Config {
	conf := subnet.Config{PodCIDR: opts.PodCIDR, ServiceCIDR: opts.ServiceCIDR, NodeCIDR: opts.NodeCIDR, MasterInterface: opts.MasterInterface}
	if opts.NetworkPolicy {
		conf.PolicyDir = opts.policyDir
	}
	return conf
}
