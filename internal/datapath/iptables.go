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

// 添加 snat 规则
func updateIptables(ipt *iptables.IPTables, conf subnet.Config) error {
	if conf.IPvlanL3() {
		// L3 流量从宿主机 OUTPUT 进入 Netfilter，不需要 L2 的 TC/PREROUTING 接管。
		if err := removeNATChain(ipt, "PREROUTING", xnetPreChain); err != nil {
			return err
		}
	} else {
		// 先于 Service DNAT 匹配 ClusterIP，供 kube-proxy 给相应的流量做 SNAT。
		if err := syncNATChain(ipt, xnetPreChain, []string{"-s", conf.NodeCIDR, "-d", conf.ServiceCIDR, "-i", deviceName, "-j", "KUBE-MARK-MASQ"}); err != nil {
			return err
		}
		if err := ipt.InsertUnique("nat", "PREROUTING", 1, "-j", xnetPreChain); err != nil {
			return err
		}
	}

	macvlanBridge := conf.Master.Type == "macvlan" && (conf.Master.Mode == "" || conf.Master.Mode == "bridge")
	l3s := conf.IPvlanL3() && conf.Master.Mode == "l3s"
	if !macvlanBridge && !conf.IPvlanL2() && !l3s {
		return removeNATChain(ipt, "POSTROUTING", xnetPostChain)
	}
	// shortcut: 只在 CNI 父接口做 SNAT；实际出口不同时需要另行配置出口规则。
	// Service 到这里可能已被 DNAT，须按连接的原始目的地址排除。
	// 对 pod 访问集群外部的网络做 snat ，这个外部网络指的是 非 podCIDR 和 serviceCIDR
	rules := [][]string{{
		"-s", conf.NodeCIDR, "-o", conf.Master.Master, "!", "-d", conf.PodCIDR,
		"-m", "addrtype", "!", "--src-type", "LOCAL",
		"-m", "conntrack", "!", "--ctorigdst", conf.ServiceCIDR, "-j", "MASQUERADE",
	}}
	if l3s {
		// 本地 Service Endpoint 的回包必须先进入宿主机，否则 IPvLAN 子设备间直接投递会绕过反向 NAT。
		rules = append(rules, []string{"-s", conf.NodeCIDR, "-d", conf.NodeCIDR, "-o", deviceName,
			"-m", "conntrack", "--ctorigdst", conf.ServiceCIDR, "-j", "MASQUERADE"})
	}
	if err := syncNATChain(ipt, xnetPostChain, rules...); err != nil {
		return err
	}
	return ipt.AppendUnique("nat", "POSTROUTING", "-j", xnetPostChain)
}

func syncNATChain(ipt *iptables.IPTables, chain string, rules ...[]string) error {
	chainExists, err := ipt.ChainExists("nat", chain)
	if err != nil {
		return err
	}
	ruleMatches := false
	if chainExists {
		installed, err := ipt.List("nat", chain)
		if err != nil {
			return err
		}
		// iptables -S 返回链定义和规则。XNet 的规则匹配范围互斥，无需比较顺序。
		ruleMatches = len(installed) == len(rules)+1
		for _, rule := range rules {
			if !ruleMatches {
				break
			}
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
	for _, rule := range rules {
		if err := ipt.Append("nat", chain, rule...); err != nil {
			return err
		}
	}
	return nil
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
