// Modified for XNet.

package datapath

import (
	"errors"
	"fmt"

	"github.com/coreos/go-iptables/iptables"

	"github.com/zjp2000/xnet/internal/subnet"
)

const (
	xnetPreChain  = "XNET-PREROUTING"
	xnetPostChain = "XNET-POSTROUTING"
)

func updateIptables(ipt *iptables.IPTables, conf subnet.Config) error {
	// 先于 Service DNAT 匹配 ClusterIP，供 kube-proxy 给相应的流量做 SNAT。
	if err := syncNATChain(ipt, xnetPreChain, "-s", conf.NodeCIDR, "-d", conf.ServiceCIDR, "-i", deviceName, "-j", "KUBE-MARK-MASQ"); err != nil {
		return err
	}
	if err := ipt.InsertUnique("nat", "PREROUTING", 1, "-j", xnetPreChain); err != nil {
		return err
	}

	macvlanBridge := conf.Master.Type == "macvlan" && (conf.Master.Mode == "" || conf.Master.Mode == "bridge")
	if !macvlanBridge && !conf.IPvlanL2() {
		return removeNATChain(ipt, "POSTROUTING", xnetPostChain)
	}
	// shortcut: 只在 CNI 父接口做 SNAT；实际出口不同时需要另行配置出口规则。
	// Service 到这里可能已被 DNAT，须按连接的原始目的地址排除。
	if err := syncNATChain(ipt, xnetPostChain,
		"-s", conf.NodeCIDR, "-o", conf.Master.Master, "!", "-d", conf.PodCIDR,
		"-m", "addrtype", "!", "--src-type", "LOCAL",
		"-m", "conntrack", "!", "--ctorigdst", conf.ServiceCIDR, "-j", "MASQUERADE"); err != nil {
		return err
	}
	return ipt.AppendUnique("nat", "POSTROUTING", "-j", xnetPostChain)
}

func syncNATChain(ipt *iptables.IPTables, chain string, rule ...string) error {
	chainExists, err := ipt.ChainExists("nat", chain)
	if err != nil {
		return err
	}
	ruleMatches := false
	if chainExists {
		rules, err := ipt.List("nat", chain)
		if err != nil {
			return err
		}
		// iptables -S 返回链定义和规则；只有一条规则且内容匹配时才复用。
		if len(rules) == 2 {
			ruleMatches, err = ipt.Exists("nat", chain, rule...)
			if err != nil {
				return err
			}
		}
	}
	if ruleMatches {
		return nil
	}
	if err := ipt.ClearChain("nat", chain); err != nil {
		return err
	}
	return ipt.Append("nat", chain, rule...)
}

func cleanIptables() error {
	ipt, err := iptables.New()
	if err != nil {
		return fmt.Errorf("open iptables for cleanup: %w", err)
	}
	return errors.Join(
		removeNATChain(ipt, "PREROUTING", xnetPreChain),
		removeNATChain(ipt, "POSTROUTING", xnetPostChain),
	)
}

func removeNATChain(ipt *iptables.IPTables, hook, chain string) error {
	// iptables-nft 的 -C 在跳转目标不存在时返回错误，而不是规则不存在。
	exists, err := ipt.ChainExists("nat", chain)
	if err != nil || !exists {
		return err
	}
	if err := ipt.DeleteIfExists("nat", hook, "-j", chain); err != nil {
		return fmt.Errorf("remove jump to %s: %w", chain, err)
	}
	if err := ipt.ClearAndDeleteChain("nat", chain); err != nil {
		return fmt.Errorf("remove chain %s: %w", chain, err)
	}
	return nil
}
