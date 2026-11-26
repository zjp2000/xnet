package datapath

import (
	"net"
	"testing"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"github.com/zjp2000/xnet/internal/subnet"
)

func TestRedirectsToXNet(t *testing.T) {
	action := netlink.NewMirredAction(2)
	action.MirredAction = netlink.TCA_INGRESS_REDIR
	mac, _ := net.ParseMAC(subnet.IPvlanDefaultGatewayMAC)
	defaultFilter := &netlink.Flower{
		FilterAttrs: netlink.FilterAttrs{Priority: tcDefaultPriority, Protocol: unix.ETH_P_IP},
		DestMac:     mac,
		Actions:     []netlink.Action{action},
	}
	for _, filter := range []netlink.Filter{
		&netlink.U32{
			FilterAttrs: netlink.FilterAttrs{Priority: tcServicePriority, Protocol: unix.ETH_P_IP},
			Actions:     []netlink.Action{action},
		},
		defaultFilter,
	} {
		if !redirectsToXNet(filter, 2) || redirectsToXNet(filter, 3) {
			t.Fatalf("%s filter must match only the XNet target", filter.Type())
		}
		filter.Attrs().Priority++
		if redirectsToXNet(filter, 2) {
			t.Fatalf("%s filter at another priority is not owned by XNet", filter.Type())
		}
		filter.Attrs().Priority--
	}
	defaultFilter.DestMac = nil
	if redirectsToXNet(defaultFilter, 2) {
		t.Fatal("flower filter without the default gateway MAC is not owned by XNet")
	}
}
