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

// NetworkInfo 计算本节点的 Pod 分配范围、宿主机接口地址和 ipvlan 网关。
// NodeCIDR 划分可分配范围，但宿主机接口仍使用集群 PodCIDR 的掩码。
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

	// 反转掩码得到主机位全为 1 的偏移，加到网段起始地址即可得到末地址。
	nodeIpv4Int := ipv4ToUint32(nodeNet.IP)
	nodeMaskInt := ^ipv4ToUint32(nodeNet.Mask)

	podIpv4Int := ipv4ToUint32(podNet.IP)
	podMaskInt := ^ipv4ToUint32(podNet.Mask)

	// 每个节点的首个可用地址留给宿主机的 xnet 接口；首段还要跳过集群网段的网络地址。
	var rangeStartOff uint32 = 1
	if nodeIpv4Int == podIpv4Int {
		rangeStartOff++
	}
	// 末段跳过集群网段的广播地址；ipvlan 还保留此前两个地址作为默认网关和 Service 网关。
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
