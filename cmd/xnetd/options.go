// Modified for XNet.

package main

import (
	"flag"
	"fmt"
	"net"
	"path/filepath"

	"k8s.io/client-go/util/homedir"

	"github.com/zjp2000/xnet/internal/datapath"
	"github.com/zjp2000/xnet/internal/subnet"
)

var (
	argKubeconfig     *string
	argPodCIDR        *string
	argServiceCIDR    *string
	argNodeCIDR       *string
	argSubnetFile     *string
	argStickCniType   *string
	argStickCniMaster *string
	argStickCniMode   *string
	argIpvlanNeighMac *string
)

func StringInArr(arr []string, toFind string) bool {
	for _, s := range arr {
		if s == toFind {
			return true
		}
	}
	return false
}

func parseArg() error {
	//fmt.Printf("ARG: %+v\n", flag)
	argKubeconfig = flag.String("kubeconfig-file", "", "(optional) absolute path to the kubeconfig file")
	argSubnetFile = flag.String("subnet-file", subnet.DefaultFile, "subnet file, default is "+subnet.DefaultFile)
	argPodCIDR = flag.String("pod-cidr", "", "cluster podCIDR, if not set, use kubeadm-config")
	argServiceCIDR = flag.String("service-cidr", "", "cluster serviceCIDR")
	argNodeCIDR = flag.String("node-cidr", "", "node CIDR")

	argStickCniType = flag.String("stick-cni-type", "macvlan", "Stick to CNI Plugin, support macvlan/ipvlan, default is macvlan")
	argStickCniMaster = flag.String("stick-cni-master", "", "Stick to CNI Plugin, master netcard")
	argStickCniMode = flag.String("stick-cni-mode", "bridge", "Stick to CNI Plugin, work mode")

	argIpvlanNeighMac = flag.String("ipvlan-neigh-mac", "", "default neigh mac address for ipvlan")

	flag.Parse()

	// 检查参数
	if *argPodCIDR != "" && (*argServiceCIDR == "" || *argNodeCIDR == "") {
		return fmt.Errorf("ERROR: user-defined pod network, you must specify ServiceCIDR and NodeCIDR.\n")
	}
	if *argKubeconfig == "" {
		*argKubeconfig = filepath.Join(homedir.HomeDir(), ".kube", "config")
	}
	if *argStickCniType != "macvlan" && *argStickCniType != "ipvlan" {
		return fmt.Errorf("ERROR: Only support macvlan/ipvlan, use 'stick-cni-type'\n")
	}
	if *argStickCniType == "macvlan" && !StringInArr([]string{"bridge", "vepa", "passthru", "private"}, *argStickCniMode) {
		return fmt.Errorf("ERROR: macvlan mode %s not supported, only support bridge, vepa, passthru and private\n", *argStickCniMode)
	}
	if *argStickCniType == "ipvlan" && !StringInArr([]string{"l2", "l3", "l3s"}, *argStickCniMode) {
		return fmt.Errorf("ERROR: ipvlan mode %s not supported, only support l2, l3 or l3s\n", *argStickCniMode)
	}

	if *argStickCniMaster == "" {
		master, err := datapath.GetDefaultGatewayInterface()
		if err != nil {
			return fmt.Errorf("ERROR: Must specify Master netcard, use 'stick-cni-master'\n")
		}
		argStickCniMaster = &master
		fmt.Printf("Use default interface %v as master netcard\n", *argStickCniMaster)
	}

	if *argIpvlanNeighMac != "" {
		_, err := net.ParseMAC(*argIpvlanNeighMac)
		if err != nil {
			return fmt.Errorf("ERROR: parse mac address fail, please check 'ipvlan-neigh-mac'\n")
		}
	}

	// 保存参数
	subnetConf.Master.Type = *argStickCniType
	subnetConf.Master.Master = *argStickCniMaster
	subnetConf.Master.Mode = *argStickCniMode
	subnetConf.DefaultNeighMac = *argIpvlanNeighMac
	return nil
}
