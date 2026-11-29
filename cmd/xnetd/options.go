// Modified for XNet.

package main

import (
	"flag"
	"fmt"
	"net"
	"path/filepath"

	"k8s.io/client-go/util/homedir"
	"k8s.io/klog/v2"

	"github.com/zjp2000/xnet/internal/datapath"
	"github.com/zjp2000/xnet/internal/subnet"
)

type options struct {
	config            subnet.Config
	kubeconfig        string
	subnetFile        string
	requestedNodeCIDR string
	networkPolicy     bool
}

func parseOptions(args []string) (options, error) {
	var opts options
	conf := &opts.config
	flags := flag.NewFlagSet("xnetd", flag.ContinueOnError)
	// Expose verbosity without enabling log file options.
	klogFlags := flag.NewFlagSet("klog", flag.ContinueOnError)
	klog.InitFlags(klogFlags)
	verbosity := klogFlags.Lookup("v")
	flags.Var(verbosity.Value, verbosity.Name, verbosity.Usage)

	flags.StringVar(&opts.kubeconfig, "kubeconfig-file", "", "(optional) absolute path to the kubeconfig file")
	flags.StringVar(&opts.subnetFile, "subnet-file", subnet.DefaultFile, "subnet file, default is "+subnet.DefaultFile)
	flags.StringVar(&conf.PodCIDR, "pod-cidr", "", "cluster podCIDR, if not set, use kubeadm-config")
	flags.StringVar(&conf.ServiceCIDR, "service-cidr", "", "cluster serviceCIDR")
	flags.StringVar(&opts.requestedNodeCIDR, "node-cidr", "", "node CIDR")
	flags.BoolVar(&opts.networkPolicy, "network-policy", false, "enable experimental IPv4 nftables NetworkPolicy (ipvlan l3s and Kubernetes only)")

	flags.StringVar(&conf.Master.Type, "stick-cni-type", "macvlan", "Stick to CNI Plugin, support macvlan/ipvlan, default is macvlan")
	flags.StringVar(&conf.Master.Master, "stick-cni-master", "", "Stick to CNI Plugin, master netcard")
	flags.StringVar(&conf.Master.Mode, "stick-cni-mode", "bridge", "CNI mode: bridge for macvlan, l2 or l3s for ipvlan")
	flags.StringVar(&conf.DefaultNeighMac, "ipvlan-neigh-mac", "", "default neigh mac address for ipvlan")

	if err := flags.Parse(args); err != nil {
		return options{}, err
	}
	return opts, nil
}

func (opts *options) validateAndDefault() error {
	conf := &opts.config
	if conf.PodCIDR != "" && (conf.ServiceCIDR == "" || opts.requestedNodeCIDR == "") {
		return fmt.Errorf("user-defined pod network requires ServiceCIDR and NodeCIDR")
	}
	if opts.kubeconfig == "" {
		opts.kubeconfig = filepath.Join(homedir.HomeDir(), ".kube", "config")
	}
	if opts.networkPolicy {
		if conf.PodCIDR != "" {
			return fmt.Errorf("NetworkPolicy requires Kubernetes configuration, not explicit CIDRs")
		}
		path, err := filepath.Abs(opts.subnetFile)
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
