// Modified for XNet.

package main

import (
	"flag"

	"k8s.io/klog/v2"

	"github.com/zjp2000/xnet/internal/agent"
	"github.com/zjp2000/xnet/internal/subnet"
)

func parseOptions(args []string) (agent.Options, error) {
	var opts agent.Options
	conf := &opts.Config
	flags := flag.NewFlagSet("xnetd", flag.ContinueOnError)
	// Expose verbosity without enabling log file options.
	klogFlags := flag.NewFlagSet("klog", flag.ContinueOnError)
	klog.InitFlags(klogFlags)
	verbosity := klogFlags.Lookup("v")
	flags.Var(verbosity.Value, verbosity.Name, verbosity.Usage)

	flags.StringVar(&opts.Kubeconfig, "kubeconfig-file", "", "(optional) absolute path to the kubeconfig file")
	flags.StringVar(&opts.SubnetFile, "subnet-file", subnet.DefaultFile, "subnet file, default is "+subnet.DefaultFile)
	flags.StringVar(&conf.PodCIDR, "pod-cidr", "", "cluster podCIDR, if not set, use kubeadm-config")
	flags.StringVar(&conf.ServiceCIDR, "service-cidr", "", "cluster serviceCIDR")
	flags.StringVar(&opts.RequestedNodeCIDR, "node-cidr", "", "node CIDR")
	flags.BoolVar(&opts.NetworkPolicy, "network-policy", false, "enable experimental IPv4 nftables NetworkPolicy (Kubernetes only)")

	flags.StringVar(&conf.MasterInterface, "master-interface", "", "parent network interface (defaults to the default route interface)")

	if err := flags.Parse(args); err != nil {
		return agent.Options{}, err
	}
	return opts, nil
}
