package agent

import (
	"fmt"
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
	InstallCNI        bool
}

// Standalone reports whether the Pod network comes from explicit CIDRs.
func (opts Options) Standalone() bool { return opts.Config.PodCIDR != "" }

// ValidateAndDefault checks the options and fills in missing defaults.
func (opts *Options) ValidateAndDefault() error {
	conf := &opts.Config
	if opts.Standalone() && (conf.ServiceCIDR == "" || opts.RequestedNodeCIDR == "") {
		return fmt.Errorf("user-defined pod network requires ServiceCIDR and NodeCIDR")
	}
	if opts.Kubeconfig == "" {
		opts.Kubeconfig = filepath.Join(homedir.HomeDir(), ".kube", "config")
	}
	conf.PolicyDir = ""
	if opts.NetworkPolicy {
		if opts.Standalone() {
			return fmt.Errorf("NetworkPolicy requires Kubernetes configuration, not explicit CIDRs")
		}
		path, err := filepath.Abs(opts.SubnetFile)
		if err != nil {
			return err
		}
		conf.PolicyDir = path + ".policy"
	}
	if conf.MasterInterface == "" {
		master, err := datapath.GetDefaultGatewayInterface()
		if err != nil {
			return fmt.Errorf("must specify master interface, use 'master-interface'")
		}
		conf.MasterInterface = master
		klog.InfoS("Using default gateway interface as CNI master", "master", master)
	}
	return nil
}
