package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"

	"github.com/containernetworking/cni/pkg/invoke"
	"github.com/containernetworking/cni/pkg/skel"
	"github.com/containernetworking/cni/pkg/types"
	current "github.com/containernetworking/cni/pkg/types/100"
	"github.com/containernetworking/cni/pkg/version"
	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"github.com/zjp2000/xnet/internal/policy/endpoint"
)

type expectedAddress struct {
	ip     netip.Addr
	prefix int
}

func cmdCheck(args *skel.CmdArgs) error {
	n, err := loadNetConf(args.StdinData)
	if err != nil {
		return fmt.Errorf("CHECK configuration: %w", err)
	}
	state, err := loadState(args.ContainerID, n.DataDir)
	if err != nil {
		return fmt.Errorf("CHECK cached ADD state: %w", err)
	}
	if args.Netns == "" {
		return errors.New("CHECK netns: CNI_NETNS is empty")
	}
	podNS, err := ns.GetNS(args.Netns)
	if err != nil {
		return fmt.Errorf("CHECK open netns: %w", err)
	}
	defer podNS.Close()
	var targetStat unix.Stat_t
	if err := unix.Fstat(int(podNS.Fd()), &targetStat); err != nil {
		return fmt.Errorf("CHECK stat netns: %w", err)
	}

	if n.RawPrevResult == nil {
		return errors.New("CHECK prevResult: required result is missing")
	}
	if err := version.ParsePrevResult(&n.NetConf); err != nil {
		return fmt.Errorf("CHECK parse prevResult: %w", err)
	}
	result, err := current.NewResultFromResult(n.PrevResult)
	if err != nil {
		return fmt.Errorf("CHECK convert prevResult: %w", err)
	}
	targetIndex, expected, err := findExpectedAddress(args, result, &targetStat)
	if err != nil {
		return fmt.Errorf("CHECK prevResult attachment: %w", err)
	}

	prev, err := delegatePrevResult(args, result, targetIndex)
	if err != nil {
		return fmt.Errorf("CHECK adapt delegate prevResult: %w", err)
	}
	delegateBytes, err := delegateCheckConfig(state.raw, prev)
	if err != nil {
		return fmt.Errorf("CHECK build delegate configuration: %w", err)
	}
	if err := runDelegateCheck(state, delegateBytes); err != nil {
		return fmt.Errorf("delegate CHECK: %w", err)
	}
	if err := checkPodNetwork(podNS, args.IfName, expected); err != nil {
		return fmt.Errorf("CHECK Pod network: %w", err)
	}
	if state.policyDir != "" {
		if err := checkPolicyEndpoint(args, state, expected, &targetStat); err != nil {
			return fmt.Errorf("CHECK policy endpoint: %w", err)
		}
	}
	return nil
}

func runDelegateCheck(state *networkState, data []byte) error {
	return invoke.DelegateCheck(context.Background(), state.pluginType, data, nil)
}

func delegateCheckConfig(cached, prev []byte) ([]byte, error) {
	var config map[string]json.RawMessage
	if err := json.Unmarshal(cached, &config); err != nil {
		return nil, err
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(prev, &object); err != nil || object == nil {
		if err == nil {
			err = errors.New("prevResult must be an object")
		}
		return nil, err
	}
	config["prevResult"] = prev
	return json.Marshal(config)
}

func delegatePrevResult(args *skel.CmdArgs, result *current.Result, targetIndex int) ([]byte, error) {
	if result == nil || targetIndex < 0 || targetIndex >= len(result.Interfaces) || result.Interfaces[targetIndex] == nil {
		return nil, errors.New("target interface is invalid")
	}
	var runtime map[string]json.RawMessage
	if err := json.Unmarshal(args.StdinData, &runtime); err != nil {
		return nil, err
	}
	prev, ok := runtime["prevResult"]
	if !ok || len(prev) == 0 || string(prev) == "null" {
		return nil, errors.New("runtime prevResult is missing")
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(prev, &object); err != nil || object == nil {
		if err == nil {
			err = errors.New("prevResult must be an object")
		}
		return nil, err
	}
	if len(result.Interfaces) == 1 && targetIndex == 0 && result.Interfaces[0].Sandbox == args.Netns {
		return prev, nil
	}

	// ipvlan CHECK validates every prevResult IP against CNI_IFNAME and compares Sandbox paths as strings.
	target := *result.Interfaces[targetIndex]
	target.Sandbox = args.Netns
	filtered := &current.Result{CNIVersion: result.CNIVersion, Interfaces: []*current.Interface{&target}, Routes: result.Routes, DNS: result.DNS}
	for _, ipc := range result.IPs {
		if ipc.Interface != nil && *ipc.Interface != targetIndex {
			continue
		}
		copy := *ipc
		copy.Interface = current.Int(0)
		filtered.IPs = append(filtered.IPs, &copy)
	}
	return json.Marshal(filtered)
}

func findExpectedAddress(args *skel.CmdArgs, result *current.Result, targetStat *unix.Stat_t) (int, expectedAddress, error) {
	if result == nil {
		return 0, expectedAddress{}, errors.New("prevResult is empty")
	}
	var indexes []int
	for i, intf := range result.Interfaces {
		if intf == nil || intf.Name != args.IfName || intf.Sandbox == "" {
			continue
		}
		same, err := sameNetNS(intf.Sandbox, targetStat)
		if err != nil {
			continue
		}
		if same {
			indexes = append(indexes, i)
		}
	}
	if len(indexes) != 1 {
		return 0, expectedAddress{}, fmt.Errorf("cannot uniquely locate interface %s in the requested netns (matches=%d)", args.IfName, len(indexes))
	}
	targetIndex := indexes[0]
	var expected expectedAddress
	count := 0
	for i, ipc := range result.IPs {
		if ipc == nil {
			return 0, expectedAddress{}, fmt.Errorf("prevResult IP entry %d is nil", i)
		}
		if ipc.Interface == nil {
			if len(result.Interfaces) != 1 || targetIndex != 0 {
				return 0, expectedAddress{}, fmt.Errorf("prevResult IP entry %d has no interface index and ownership is ambiguous", i)
			}
		} else if *ipc.Interface < 0 || *ipc.Interface >= len(result.Interfaces) {
			return 0, expectedAddress{}, fmt.Errorf("prevResult IP entry %d interface index %d is out of range", i, *ipc.Interface)
		} else if result.Interfaces[*ipc.Interface] == nil {
			return 0, expectedAddress{}, fmt.Errorf("prevResult IP entry %d refers to a nil interface", i)
		}
		isTarget := ipc.Interface == nil || *ipc.Interface == targetIndex
		if !isTarget {
			continue
		}
		ip := ipc.Address.IP.To4()
		prefix, bits := ipc.Address.Mask.Size()
		if ip == nil || bits != 32 || prefix < 0 {
			return 0, expectedAddress{}, fmt.Errorf("prevResult target IP entry %d is not a valid IPv4 address/prefix", i)
		}
		addr, ok := netip.AddrFromSlice(ip)
		if !ok {
			return 0, expectedAddress{}, fmt.Errorf("prevResult target IP entry %d has an invalid IPv4 address", i)
		}
		expected = expectedAddress{ip: addr, prefix: prefix}
		count++
	}
	if count != 1 {
		return 0, expectedAddress{}, fmt.Errorf("prevResult has %d IPv4 addresses for interface %s; expected one", count, args.IfName)
	}
	return targetIndex, expected, nil
}

func sameNetNS(path string, target *unix.Stat_t) (bool, error) {
	n, err := ns.GetNS(path)
	if err != nil {
		return false, err
	}
	defer n.Close()
	var info unix.Stat_t
	if err := unix.Fstat(int(n.Fd()), &info); err != nil {
		return false, err
	}
	return info.Dev == target.Dev && info.Ino == target.Ino, nil
}

func checkPodNetwork(podNS ns.NetNS, ifName string, expected expectedAddress) error {
	return podNS.Do(func(ns.NetNS) error {
		link, err := netlink.LinkByName(ifName)
		if err != nil {
			return fmt.Errorf("find interface %s: %w", ifName, err)
		}
		ipvlan, ok := link.(*netlink.IPVlan)
		if !ok {
			return fmt.Errorf("interface %s is not ipvlan", ifName)
		}
		if ipvlan.Mode != netlink.IPVLAN_MODE_L3S {
			return fmt.Errorf("interface %s is not ipvlan L3S", ifName)
		}
		if link.Attrs().Flags&net.FlagUp == 0 {
			return fmt.Errorf("interface %s is not UP", ifName)
		}
		addresses, err := netlink.AddrList(link, netlink.FAMILY_V4)
		if err != nil {
			return fmt.Errorf("list IPv4 addresses on %s: %w", ifName, err)
		}
		addressFound := false
		for _, address := range addresses {
			if address.IPNet == nil || address.IPNet.IP.To4() == nil {
				continue
			}
			ip, ok := netip.AddrFromSlice(address.IPNet.IP.To4())
			prefix, bits := address.IPNet.Mask.Size()
			if ok && ip == expected.ip && bits == 32 && prefix == expected.prefix {
				addressFound = true
				break
			}
		}
		if !addressFound {
			return fmt.Errorf("interface %s is missing expected IPv4 %s/%d", ifName, expected.ip, expected.prefix)
		}
		routes, err := netlink.RouteListFiltered(netlink.FAMILY_V4,
			&netlink.Route{Table: unix.RT_TABLE_MAIN, LinkIndex: link.Attrs().Index},
			netlink.RT_FILTER_TABLE|netlink.RT_FILTER_OIF)
		if err != nil {
			return fmt.Errorf("list main-table IPv4 routes on %s: %w", ifName, err)
		}
		for _, route := range routes {
			if isIPv4Default(route.Dst) && route.Scope == netlink.SCOPE_LINK && route.Gw == nil {
				return nil
			}
		}
		return fmt.Errorf("interface %s has no main-table IPv4 default route with scope link and no gateway", ifName)
	})
}

func checkPolicyEndpoint(args *skel.CmdArgs, state *networkState, expected expectedAddress, targetStat *unix.Stat_t) error {
	e, err := endpoint.ReadRecord(state.policyDir, args.ContainerID, state.policyRecord)
	if err != nil {
		return err
	}
	if e.IP != expected.ip || e.IfName != args.IfName {
		return errors.New("registered IP or interface does not match the current attachment")
	}
	if err := e.CheckNetNSIdentity(); err != nil {
		return fmt.Errorf("registered netns identity: %w", err)
	}
	registeredNS, err := e.OpenNS()
	if err != nil {
		return fmt.Errorf("open registered netns: %w", err)
	}
	var registeredStat unix.Stat_t
	statErr := unix.Fstat(int(registeredNS.Fd()), &registeredStat)
	_ = registeredNS.Close()
	if statErr != nil {
		return fmt.Errorf("stat registered netns: %w", statErr)
	}
	if registeredStat.Dev != targetStat.Dev || registeredStat.Ino != targetStat.Ino {
		return errors.New("registered netns does not match the current attachment")
	}
	requested, hasIdentity, err := requestedPolicyEndpoint(args)
	if err != nil {
		return err
	}
	if hasIdentity {
		if requested.Namespace == "" || requested.Name == "" || requested.UID == "" {
			return errors.New("incomplete Kubernetes Pod identity in CNI args")
		}
		if requested.Namespace != e.Namespace || requested.Name != e.Name || requested.UID != e.UID {
			return errors.New("registered Pod identity does not match CNI args")
		}
	}
	return nil
}

func requestedPolicyEndpoint(args *skel.CmdArgs) (endpoint.Endpoint, bool, error) {
	meta := struct {
		types.CommonArgs
		K8S_POD_NAMESPACE types.UnmarshallableString
		K8S_POD_NAME      types.UnmarshallableString
		K8S_POD_UID       types.UnmarshallableString
	}{CommonArgs: types.CommonArgs{IgnoreUnknown: true}}
	if err := types.LoadArgs(args.Args, &meta); err != nil {
		return endpoint.Endpoint{}, false, fmt.Errorf("read Kubernetes CNI args: %w", err)
	}
	ep := endpoint.Endpoint{
		Namespace: string(meta.K8S_POD_NAMESPACE), Name: string(meta.K8S_POD_NAME), UID: string(meta.K8S_POD_UID),
		NetNS: args.Netns, IfName: args.IfName,
	}
	return ep, ep.Namespace != "" || ep.Name != "" || ep.UID != "", nil
}
