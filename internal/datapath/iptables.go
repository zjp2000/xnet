// Modified for XNet.

package datapath

import (
	"fmt"

	"github.com/coreos/go-iptables/iptables"

	"github.com/zjp2000/xnet/internal/subnet"
)

const xnetPreChain = "XNET-PREROUTING"

func updateIptables(ipt *iptables.IPTables, conf subnet.Config) error {
	// 为经 xnet 进入的本节点 Pod 到 Service 的流量打标记，供 kube-proxy 后续做 SNAT。
	rule := []string{"-s", conf.NodeCIDR, "-d", conf.ServiceCIDR, "-i", deviceName, "-j", "KUBE-MARK-MASQ"}
	chainExists, err := ipt.ChainExists("nat", xnetPreChain)
	if err != nil {
		return err
	}
	ruleMatches := false
	if chainExists {
		rules, err := ipt.List("nat", xnetPreChain)
		if err != nil {
			return err
		}
		// iptables -S 返回链定义和规则；只有一条规则且内容匹配时才复用。
		if len(rules) == 2 {
			ruleMatches, err = ipt.Exists("nat", xnetPreChain, rule...)
			if err != nil {
				return err
			}
		}
	}
	if !ruleMatches {
		if err := ipt.ClearChain("nat", xnetPreChain); err != nil {
			return err
		}
		if err := ipt.Append("nat", xnetPreChain, rule...); err != nil {
			return err
		}
	}
	// 首次挂接时插到链首，在 Service DNAT 改写目的地址之前匹配原始 Service IP。
	return ipt.InsertUnique("nat", "PREROUTING", 1, "-j", xnetPreChain)
}

func cleanIptables() error {
	ipt, err := iptables.New()
	if err != nil {
		return fmt.Errorf("open iptables for cleanup: %w", err)
	}
	if err := ipt.DeleteIfExists("nat", "PREROUTING", "-j", xnetPreChain); err != nil {
		return fmt.Errorf("remove jump to %s: %w", xnetPreChain, err)
	}
	if err := ipt.ClearAndDeleteChain("nat", xnetPreChain); err != nil {
		return fmt.Errorf("remove chain %s: %w", xnetPreChain, err)
	}
	return nil
}
