package datapath

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"

	"github.com/zjp2000/xnet/internal/subnet"
)

// XNet exclusively owns protocol 200 in IPv4 main, except for default routes.
const hostGWProtocol netlink.RouteProtocol = 200

func (r hostGWRoute) netlinkRoute() netlink.Route {
	return netlink.Route{
		Dst: &net.IPNet{IP: r.dst.Addr().AsSlice(), Mask: net.CIDRMask(r.dst.Bits(), 32)},
		Gw:  r.gw.AsSlice(), LinkIndex: r.link, Protocol: hostGWProtocol,
		Table: unix.RT_TABLE_MAIN, Family: unix.AF_INET, Type: unix.RTN_UNICAST,
	}
}

func SyncHostGWRoutes(conf subnet.Config, local string, peers []HostGWPeer) error {
	master, err := netlink.LinkByName(conf.MasterInterface)
	if err != nil {
		return fmt.Errorf("find host-gw master %q: %w", conf.MasterInterface, err)
	}
	desired, err := hostGWRoutes(conf, local, master.Attrs().Index, peers)
	if err != nil {
		return err
	}
	return syncHostGWRoutes(desired, listMainRoutes, netlink.RouteDel, netlink.RouteReplace, netlink.RouteAdd)
}

func CleanHostGWRoutes() error { return cleanHostGWRoutes(listMainRoutes, netlink.RouteDel) }

type routeReader func() ([]netlink.Route, error)
type routeWriter func(*netlink.Route) error

func cleanHostGWRoutes(read routeReader, del routeWriter) error {
	plan, err := readHostGWPlan(read, nil)
	if err != nil {
		return err
	}
	deleteErr := applyHostGWRoutes(plan, read, del, nil, nil)
	plan, err = readHostGWPlan(read, nil)
	if err != nil {
		return errors.Join(deleteErr, fmt.Errorf("verify host-gw cleanup: %w", err))
	}
	if len(plan.delete) > 0 {
		return errors.Join(deleteErr, fmt.Errorf("verify host-gw cleanup: %d managed route(s) remain, including %s", len(plan.delete), plan.delete[0].Dst))
	}
	return deleteErr
}

func syncHostGWRoutes(desired []hostGWRoute, read routeReader, del, replace, add routeWriter) error {
	plan, err := readHostGWPlan(read, desired)
	if err != nil {
		return err
	}
	return applyHostGWRoutes(plan, read, del, replace, add)
}

func readHostGWPlan(read routeReader, desired []hostGWRoute) (routePlan, error) {
	current, err := read()
	if err != nil {
		return routePlan{}, err
	}
	return planHostGWRoutes(current, desired)
}

func applyHostGWRoutes(plan routePlan, read routeReader, del, replace, add routeWriter) error {
	var deleteErr error
	for _, route := range plan.delete {
		if err := del(route); err != nil && !errors.Is(err, unix.ESRCH) {
			deleteErr = errors.Join(deleteErr, fmt.Errorf("delete host-gw route %s (metric %d, scope %d, type %d): %w", route, route.Priority, route.Scope, route.Type, err))
		}
	}
	if deleteErr != nil {
		return deleteErr
	}
	if len(plan.replace) > 0 {
		if err := recheckReplacements(plan.replace, read); err != nil {
			return err
		}
	}
	for _, op := range plan.replace {
		route := op.new.netlinkRoute()
		if err := replace(&route); err != nil {
			return fmt.Errorf("replace host-gw route %s via %s ifindex %d: %w", op.new.dst, op.new.gw, op.new.link, err)
		}
	}
	for _, op := range plan.add {
		route := op.netlinkRoute()
		if err := add(&route); err != nil {
			return fmt.Errorf("add host-gw route %s via %s ifindex %d: %w", op.dst, op.gw, op.link, err)
		}
	}
	return nil
}

func recheckReplacements(ops []routeReplacement, read routeReader) error {
	// IPv4 FIB dumps cannot filter on destination; FIB_MATCH returns only the
	// winning alias. Recheck every exact prefix in one fresh main-table dump.
	current, err := read()
	if err != nil {
		return fmt.Errorf("recheck host-gw replacements: %w", err)
	}
	old := make(map[netip.Prefix]*netlink.Route, len(ops))
	for _, op := range ops {
		old[op.new.dst] = op.old
	}
	for i := range current {
		r := &current[i]
		p, err := managedPrefix(r)
		if err != nil {
			return err
		}
		if want, ok := old[p]; ok {
			if want == nil || r.Protocol != hostGWProtocol || !ordinaryHostGW(r) || !r.Equal(*want) {
				return fmt.Errorf("recheck host-gw replacement for %s: route no longer uniquely matches the plan", p)
			}
			old[p] = nil
		}
	}
	for _, op := range ops {
		if old[op.new.dst] != nil {
			return fmt.Errorf("recheck host-gw replacement for %s: planned route disappeared", op.new.dst)
		}
	}
	return nil
}

func listMainRoutes() ([]netlink.Route, error) {
	const operation = "list IPv4 main routing table"
	socket, err := nl.GetNetlinkSocketAt(netns.None(), netns.None(), unix.NETLINK_ROUTE)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", operation, err)
	}
	defer socket.Close()
	if err := socket.SetSendTimeout(&nl.SocketTimeoutTv); err != nil {
		return nil, fmt.Errorf("%s: %w", operation, err)
	}
	if err := socket.SetReceiveTimeout(&nl.SocketTimeoutTv); err != nil {
		return nil, fmt.Errorf("%s: %w", operation, err)
	}
	if err := unix.SetsockoptInt(socket.GetFd(), unix.SOL_NETLINK, unix.NETLINK_GET_STRICT_CHK, 1); err != nil {
		return nil, fmt.Errorf("%s: enable kernel table filtering: %w", operation, err)
	}
	req := nl.NewNetlinkRequest(unix.RTM_GETROUTE, unix.NLM_F_DUMP)
	req.Sockets = map[int]*nl.SocketHandle{unix.NETLINK_ROUTE: {Socket: socket}}
	req.AddData(&nl.RtMsg{RtMsg: unix.RtMsg{Family: unix.AF_INET, Table: unix.RT_TABLE_MAIN}})
	var routes []netlink.Route
	var decodeErr error
	err = req.ExecuteIter(unix.NETLINK_ROUTE, unix.RTM_NEWROUTE, func(msg []byte) bool {
		route, err := decodeMainRoute(msg)
		if err != nil {
			decodeErr = err
			return false
		}
		if route.Dst != nil {
			routes = append(routes, route)
		}
		return true
	})
	// A fresh namespace may not have an IPv4 main FIB yet.
	if errors.Is(err, unix.ENOENT) && len(routes) == 0 && decodeErr == nil {
		return nil, nil
	}
	if err := errors.Join(err, decodeErr); err != nil {
		return nil, fmt.Errorf("%s: %w", operation, err)
	}
	return routes, nil
}

// netlink v1.3.1 drops attributes such as RTA_NH_ID and some encapsulations.
// Retain every supported delete selector; reject managed records we can't round-trip.
func decodeMainRoute(msg []byte) (netlink.Route, error) {
	if len(msg) < unix.SizeofRtMsg {
		return netlink.Route{}, errors.New("short route message")
	}
	h := nl.DeserializeRtMsg(msg)
	if h.Family != unix.AF_INET || h.Table != unix.RT_TABLE_MAIN || h.Dst_len == 0 || h.Flags&unix.RTM_F_CLONED != 0 {
		return netlink.Route{}, nil
	}
	r := netlink.Route{Table: int(h.Table), Family: int(h.Family), Protocol: netlink.RouteProtocol(h.Protocol),
		Type: int(h.Type), Scope: netlink.Scope(h.Scope), Tos: int(h.Tos), Flags: int(h.Flags)}
	attrs, err := nl.ParseRouteAttr(msg[h.Len():])
	if err != nil {
		return r, err
	}
	var unsupported uint16
	for _, attr := range attrs {
		switch attr.Attr.Type {
		case unix.RTA_DST:
			r.Dst = &net.IPNet{IP: attr.Value, Mask: net.CIDRMask(int(h.Dst_len), 32)}
		case unix.RTA_TABLE:
			if len(attr.Value) != 4 || binary.NativeEndian.Uint32(attr.Value) != unix.RT_TABLE_MAIN {
				return netlink.Route{}, nil
			}
		default:
			if r.Protocol != hostGWProtocol {
				continue
			}
			switch attr.Attr.Type {
			case unix.RTA_GATEWAY:
				r.Gw = attr.Value
			case unix.RTA_PREFSRC:
				r.Src = attr.Value
			case unix.RTA_OIF, unix.RTA_PRIORITY, unix.RTA_FLOW:
				if len(attr.Value) != 4 {
					unsupported = attr.Attr.Type
					continue
				}
				value := int(binary.NativeEndian.Uint32(attr.Value))
				switch attr.Attr.Type {
				case unix.RTA_OIF:
					r.LinkIndex = value
				case unix.RTA_PRIORITY:
					r.Priority = value
				case unix.RTA_FLOW:
					r.Realm = value
				}
			case unix.RTA_MULTIPATH:
				r.MultiPath, err = decodeRouteHops(attr.Value)
				if err != nil {
					return r, fmt.Errorf("managed host-gw route %v/%d: %w", r.Dst, h.Dst_len, err)
				}
			default:
				unsupported = attr.Attr.Type
			}
		}
	}
	if r.Dst == nil || r.Dst.Mask == nil || len(r.Dst.IP) != net.IPv4len {
		return r, fmt.Errorf("invalid IPv4 destination for route %s/%d (protocol %d)", r.Dst, h.Dst_len, r.Protocol)
	}
	if r.Protocol == hostGWProtocol {
		if unsupported != 0 || h.Src_len != 0 || r.Priority < 0 || r.Realm < 0 || r.LinkIndex < 0 ||
			(r.Gw != nil && len(r.Gw) != net.IPv4len) || (r.Src != nil && len(r.Src) != net.IPv4len) ||
			(len(r.MultiPath) > 0 && (r.Gw != nil || r.LinkIndex != 0)) ||
			(r.Type == unix.RTN_UNICAST && r.LinkIndex == 0 && len(r.MultiPath) == 0) {
			return r, fmt.Errorf("cannot safely identify managed host-gw route %s (attribute %d)", r.Dst, unsupported)
		}
	}
	return r, nil
}

func decodeRouteHops(data []byte) ([]*netlink.NexthopInfo, error) {
	var hops []*netlink.NexthopInfo
	for len(data) >= unix.SizeofRtNexthop {
		h := nl.DeserializeRtNexthop(data)
		size := int(h.RtNexthop.Len)
		if size < unix.SizeofRtNexthop || size > len(data) || size%4 != 0 || h.Ifindex <= 0 {
			break
		}
		hop := &netlink.NexthopInfo{LinkIndex: int(h.Ifindex), Hops: int(h.Hops), Flags: int(h.Flags)}
		attrs, err := nl.ParseRouteAttr(data[unix.SizeofRtNexthop:size])
		if err != nil {
			return nil, err
		}
		for _, attr := range attrs {
			if attr.Attr.Type != unix.RTA_GATEWAY || len(attr.Value) != net.IPv4len {
				return nil, fmt.Errorf("unsupported multipath attribute %d", attr.Attr.Type)
			}
			hop.Gw = attr.Value
		}
		hops = append(hops, hop)
		data = data[size:]
	}
	if len(data) != 0 || len(hops) == 0 {
		return nil, errors.New("invalid multipath nexthops")
	}
	return hops, nil
}
