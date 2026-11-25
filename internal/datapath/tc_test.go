package datapath

import (
	"testing"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

func TestRedirectsToXNet(t *testing.T) {
	action := netlink.NewMirredAction(2)
	action.MirredAction = netlink.TCA_INGRESS_REDIR
	filter := &netlink.U32{
		FilterAttrs: netlink.FilterAttrs{Priority: tcPriority, Protocol: unix.ETH_P_IP},
		Actions:     []netlink.Action{action},
	}
	if !redirectsToXNet(filter, 2) || redirectsToXNet(filter, 3) {
		t.Fatal("filter must match only the XNet target")
	}
	filter.Priority--
	if redirectsToXNet(filter, 2) {
		t.Fatal("filter at another priority is not owned by XNet")
	}
}
