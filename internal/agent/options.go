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
	Kubeconfig, SubnetFile, MasterInterface string
	NetworkPolicy, InstallCNI               bool
	policyDir                               string
}

func (opts *Options) ValidateAndDefault() error {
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
	conf := subnet.Config{MasterInterface: opts.MasterInterface}
	if opts.NetworkPolicy {
		conf.PolicyDir = opts.policyDir
	}
	return conf
}
