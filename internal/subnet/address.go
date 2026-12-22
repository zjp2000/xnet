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

// NetworkInfo 计算本节点的 Pod 分配范围（含两端）和宿主机 xnet 接口地址。
func NetworkInfo(conf *Config) (start, end net.IP, nodeAddr *net.IPNet, err error) {
	podNet, err := ParseIPv4CIDR("podCIDR", conf.PodCIDR)
	if err != nil {
		return nil, nil, nil, err
	}
	nodeNet, err := ParseIPv4CIDR("nodeCIDR", conf.NodeCIDR)
	if err != nil {
		return nil, nil, nil, err
	}
	podBits, _ := podNet.Mask.Size()
	nodeBits, _ := nodeNet.Mask.Size()
	if nodeBits < podBits || !podNet.Contains(nodeNet.IP) {
		return nil, nil, nil, fmt.Errorf("nodeCIDR %s is outside podCIDR %s", nodeNet, podNet)
	}

	nodeStart := ipv4ToUint32(nodeNet.IP)
	hostMask := ^ipv4ToUint32(nodeNet.Mask)
	if hostMask < 3 {
		return nil, nil, nil, fmt.Errorf("nodeCIDR %s has no addresses left for Pods", nodeNet)
	}
	return uint32ToIPv4(nodeStart + 2), uint32ToIPv4(nodeStart + hostMask - 1),
		&net.IPNet{IP: uint32ToIPv4(nodeStart + 1), Mask: nodeNet.Mask}, nil
}
