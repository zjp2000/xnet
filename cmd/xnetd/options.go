// Modified for XNet.

package main

import (
	"flag"
	"fmt"
	"net"
	"path/filepath"
	"slices"

	"k8s.io/client-go/util/homedir"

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
		return fmt.Errorf("ERROR: user-defined pod network, you must specify ServiceCIDR and NodeCIDR.\n")
	}
	if opts.kubeconfig == "" {
		opts.kubeconfig = filepath.Join(homedir.HomeDir(), ".kube", "config")
	}
	if conf.Master.Type != "macvlan" && conf.Master.Type != "ipvlan" {
		return fmt.Errorf("ERROR: Only support macvlan/ipvlan, use 'stick-cni-type'\n")
	}
	if conf.Master.Type == "macvlan" && !slices.Contains([]string{"bridge", "vepa", "passthru", "private"}, conf.Master.Mode) {
		return fmt.Errorf("ERROR: macvlan mode %s not supported, only support bridge, vepa, passthru and private\n", conf.Master.Mode)
	}
	if conf.Master.Type == "ipvlan" && !slices.Contains([]string{"l2", "l3", "l3s"}, conf.Master.Mode) {
		return fmt.Errorf("ERROR: ipvlan mode %s not supported, only support l2, l3 or l3s\n", conf.Master.Mode)
	}

	if conf.Master.Master == "" {
		master, err := datapath.GetDefaultGatewayInterface()
		if err != nil {
			return fmt.Errorf("ERROR: Must specify Master netcard, use 'stick-cni-master'\n")
		}
		conf.Master.Master = master
		fmt.Printf("Use default interface %v as master netcard\n", master)
	}

	if conf.DefaultNeighMac != "" {
		if _, err := net.ParseMAC(conf.DefaultNeighMac); err != nil {
			return fmt.Errorf("ERROR: parse mac address fail, please check 'ipvlan-neigh-mac'\n")
		}
	}
	return nil
}
