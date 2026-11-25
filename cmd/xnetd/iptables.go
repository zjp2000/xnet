// Adapted from Glue for XNet (see README.md).

package main

import (
	"fmt"

	"github.com/coreos/go-iptables/iptables"

	"github.com/zjp2000/xnet/internal/subnet"
)

const DefaultXNetPREChainName = "XNET-PREROUTING"

/*
// 在 PREROUTING 链上增加规则
iptables -t nat -N XNET-PREROUTING
iptables -t nat -I PREROUTING -j XNET-PREROUTING
iptables -t nat -A XNET-PREROUTING -s 172.24.0.0/24 -d 172.23.0.0/24 -i xnet -j KUBE-MARK-MASQ
*/
func UpdateIptables(conf subnet.Config) error {
	fmt.Printf("Update iptables...\n")
	ipt, err := iptables.New()
	if err != nil {
		fmt.Printf("Get iptables handler fail - %v\n", err)
		return err
	}

	fmt.Printf("check iptables rules...\n")
	isExists, err := ipt.ChainExists("nat", DefaultXNetPREChainName)
	if err == nil && isExists {
		fmt.Printf("iptables rules exist, skip...\n")
		return nil
	}

	err = ipt.NewChain("nat", DefaultXNetPREChainName)
	if err != nil {
		fmt.Printf("iptables create chain %v fail - %v\n", DefaultXNetPREChainName, err)
		return err
	}

	err = ipt.Append("nat", DefaultXNetPREChainName,
		"-s", conf.NodeCIDR,
		"-d", conf.ServiceCIDR,
		"-i", DefaltXNetDeviceName, "-j", "KUBE-MARK-MASQ")
	if err != nil {
		fmt.Printf("iptables append rule to chain %v fail - %v\n", DefaultXNetPREChainName, err)
		return err
	}

	err = ipt.Insert("nat", "PREROUTING", 1, "-j", DefaultXNetPREChainName)
	if err != nil {
		fmt.Printf("iptables insert chain %v to PREROUTING fail\n", DefaultXNetPREChainName)
		return err
	}

	fmt.Printf("iptables rules update success\n")
	return nil
}

/*
// 在 PREROUTING 链上删除规则
iptables -t nat -D PREROUTING -j XNET-PREROUTING
iptables -t nat -F XNET-PREROUTING
iptables -t nat -X XNET-PREROUTING
*/
func CleanIptables() error {
	fmt.Printf("Clean iptables...\n")
	ipt, err := iptables.New()
	if err != nil {
		fmt.Printf("Get iptables handler fail - %v\n", err)
		return err
	}

	fmt.Printf("delete iptables rules...\n")
	ipt.Delete("nat", "PREROUTING", "-j", DefaultXNetPREChainName)
	ipt.ClearChain("nat", DefaultXNetPREChainName)
	ipt.DeleteChain("nat", DefaultXNetPREChainName)

	return nil
}
