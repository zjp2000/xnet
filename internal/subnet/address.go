// Adapted from Glue for XNet (see README.md).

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

// NetworkInfo returns the Pod allocation range, node IP and ipvlan gateways.
func NetworkInfo(subnet *Config) (start, end, nodeIP, ipvlanGateway, ipvlanServiceGateway net.IP, err error) {
	/*
		每个Node对应一个网段，该网段的最后一个地址给Node节点使用，节点上的地址有差异
		- 最后一个Node的地址为x.x.x.254，其他Node的地址为x.x.x.255
	*/
	_, nodeIpv4Net, err := net.ParseCIDR(subnet.NodeCIDR)
	if err != nil {
		return nil, nil, nil, nil, nil, fmt.Errorf("parse node CIDR failed")
	}
	_, podIpv4Net, _ := net.ParseCIDR(subnet.PodCIDR)

	/* 将pod地址段和node地址段转换成UINT32类型，方便计算 */
	nodeIpv4Int := ipv4ToUint32(nodeIpv4Net.IP)
	nodeMaskInt := ^ipv4ToUint32(nodeIpv4Net.Mask)

	podIpv4Int := ipv4ToUint32(podIpv4Net.IP)
	podMaskInt := ^ipv4ToUint32(podIpv4Net.Mask)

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
	var rangeEndOff uint32 = nodeMaskInt
	if nodeIpv4Int+nodeMaskInt == podIpv4Int+podMaskInt {
		if subnet.Master.Type == "macvlan" {
			rangeEndOff -= 1 // macvlan最后一个节点减掉一个地址
		} else {
			rangeEndOff -= 3 // ipvlan最后一个节点减掉三个地址
		}
	}
	ipvlanGW := uint32ToIPv4(podIpv4Int + podMaskInt - 1)
	ipvlanSvcGW := uint32ToIPv4(podIpv4Int + podMaskInt - 2)

	return uint32ToIPv4(nodeIpv4Int + rangeStartOff),
		uint32ToIPv4(nodeIpv4Int + rangeEndOff),
		uint32ToIPv4(nodeIpv4Int + rangeStartOff - 1),
		ipvlanGW,
		ipvlanSvcGW,
		nil
}
