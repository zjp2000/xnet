// Modified for XNet.

package main

import (
	"flag"
	"fmt"
	"net"
	"path/filepath"
	"slices"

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

	flags.StringVar(&conf.Master.Type, "stick-cni-type", "macvlan", "Stick to CNI Plugin, support macvlan/ipvlan, default is macvlan")
	flags.StringVar(&conf.Master.Master, "stick-cni-master", "", "Stick to CNI Plugin, master netcard")
	flags.StringVar(&conf.Master.Mode, "stick-cni-mode", "bridge", "Stick to CNI Plugin, work mode")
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
	if conf.Master.Type != "macvlan" && conf.Master.Type != "ipvlan" {
		return fmt.Errorf("only support macvlan/ipvlan, use 'stick-cni-type'")
	}
	if conf.Master.Type == "macvlan" && !slices.Contains([]string{"bridge", "vepa", "passthru", "private"}, conf.Master.Mode) {
		return fmt.Errorf("macvlan mode %s not supported, only support bridge, vepa, passthru and private", conf.Master.Mode)
	}
	if conf.Master.Type == "ipvlan" && !slices.Contains([]string{"l2", "l3", "l3s"}, conf.Master.Mode) {
		return fmt.Errorf("ipvlan mode %s not supported, only support l2, l3 or l3s", conf.Master.Mode)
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
