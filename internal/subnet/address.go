// Modified for XNet.

package subnet

import (
	"fmt"
	"net"
)

func ipv4ToUint32(ip []byte) uint32 {
	return (uint32(ip[0]) << 24) | (uint32(ip[1]) << 16) | (uint32(ip[2]) << 8) | uint32(ip[3])
}

func uint32ToIPv4(i uint32) net.IP {
	return net.IPv4(byte(i>>24), byte(i>>16), byte(i>>8), byte(i))
}

// ParseIPv4CIDR parses one CIDR supported by the IPv4-only data plane.
func ParseIPv4CIDR(field, value string) (*net.IPNet, error) {
	_, network, err := net.ParseCIDR(value)
	if err == nil {
		if _, bits := network.Mask.Size(); bits == 32 {
			return network, nil
		}
	}
	return nil, fmt.Errorf("%s must be an IPv4 CIDR, got %q", field, value)
}

// NetworkInfo returns the Pod allocation range, node address with the Pod mask,
// and ipvlan gateways.
func NetworkInfo(conf *Config) (start, end net.IP, nodeAddr *net.IPNet, ipvlanGateway, ipvlanServiceGateway net.IP, err error) {
	podNet, err := ParseIPv4CIDR("podCIDR", conf.PodCIDR)
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}
	nodeNet, err := ParseIPv4CIDR("nodeCIDR", conf.NodeCIDR)
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}
	podBits, _ := podNet.Mask.Size()
	nodeBits, _ := nodeNet.Mask.Size()
	if nodeBits < podBits || !podNet.Contains(nodeNet.IP) {
		return nil, nil, nil, nil, nil, fmt.Errorf("nodeCIDR %s is outside podCIDR %s", nodeNet, podNet)
	}

	/* 将pod地址段和node地址段转换成UINT32类型，方便计算 */
	nodeIpv4Int := ipv4ToUint32(nodeNet.IP)
	nodeMaskInt := ^ipv4ToUint32(nodeNet.Mask)

	podIpv4Int := ipv4ToUint32(podNet.IP)
	podMaskInt := ^ipv4ToUint32(podNet.Mask)

	/*
		计算本节点负责的地址范围：
		1. 第一个节点上的第一个地址 和 最后一个节点的最后一个地址 不可用，需要排除掉；
		2. 每个节点上的第一个有效地址留给节点用，pod从第2个地址开始分配；
		3. 整个pod网段的最后一个有效地址预留，可以考虑作为全网的默认网关 172.24.7.254
		4. 整个pod网段的倒数第二个有效地址预留，作为服务网络的默认网关：172.24.7.253
	*/
	var rangeStartOff uint32 = 1
	if nodeIpv4Int == podIpv4Int {
		rangeStartOff++ // 第一个节点减掉一个地址
	}
	var reservedEnd uint32
	if nodeIpv4Int+nodeMaskInt == podIpv4Int+podMaskInt {
		if conf.Master.Type == "macvlan" {
			reservedEnd = 1
		} else {
			reservedEnd = 3
		}
	}
	if nodeMaskInt < rangeStartOff+reservedEnd {
		return nil, nil, nil, nil, nil, fmt.Errorf("nodeCIDR %s has no addresses left for Pods", nodeNet)
	}
	ipvlanGW := uint32ToIPv4(podIpv4Int + podMaskInt - 1)
	ipvlanSvcGW := uint32ToIPv4(podIpv4Int + podMaskInt - 2)

	return uint32ToIPv4(nodeIpv4Int + rangeStartOff),
		uint32ToIPv4(nodeIpv4Int + nodeMaskInt - reservedEnd),
		&net.IPNet{IP: uint32ToIPv4(nodeIpv4Int + rangeStartOff - 1), Mask: podNet.Mask},
		ipvlanGW,
		ipvlanSvcGW,
		nil
}
