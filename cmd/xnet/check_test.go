package main

import (
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/containernetworking/cni/pkg/skel"
	"github.com/containernetworking/cni/pkg/types"
	current "github.com/containernetworking/cni/pkg/types/100"
	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

func TestDelegateCheckConfigInjectsRuntimeResult(t *testing.T) {
	cached := []byte(`{"type":"ipvlan","mtu":1400,"xnetPolicyDir":"/policy","xnetPolicyRecord":"record"}`)
	prevResult := []byte(`{"cniVersion":"1.0.0","interfaces":[{"name":"eth0","sandbox":"/run/netns/pod"}],"ips":[],"unknown":{"large":9007199254740993}}`)
	got, err := delegateCheckConfig(cached, prevResult)
	if err != nil {
		t.Fatal(err)
	}
	var config map[string]json.RawMessage
	if err := json.Unmarshal(got, &config); err != nil {
		t.Fatal(err)
	}
	if string(config["prevResult"]) != string(prevResult) {
		t.Fatalf("prevResult was rewritten: got %s, want %s", config["prevResult"], prevResult)
	}
	var prev map[string]json.RawMessage
	if err := json.Unmarshal(config["prevResult"], &prev); err != nil || len(prev["interfaces"]) == 0 || string(prev["unknown"]) != `{"large":9007199254740993}` {
		t.Fatalf("runtime prevResult missing from delegate stdin: %s, %v", got, err)
	}
	for _, key := range []string{"type", "mtu", "xnetPolicyDir", "xnetPolicyRecord"} {
		if _, ok := config[key]; !ok {
			t.Fatalf("cached extension %s was lost", key)
		}
	}
	for _, tc := range []struct {
		name string
		prev []byte
	}{
		{name: "empty"},
		{name: "invalid", prev: []byte(`{`)},
		{name: "null", prev: []byte(`null`)},
		{name: "array", prev: []byte(`[]`)},
		{name: "scalar", prev: []byte(`1`)},
	} {
		t.Run("prevResult/"+tc.name, func(t *testing.T) {
			if _, err := delegateCheckConfig(cached, tc.prev); err == nil {
				t.Fatal("invalid prevResult accepted")
			}
		})
	}
	for _, cachedConfig := range [][]byte{[]byte(`null`), []byte(`{`)} {
		if _, err := delegateCheckConfig(cachedConfig, prevResult); err == nil {
			t.Fatalf("invalid cached configuration accepted: %s", cachedConfig)
		}
	}
}

func TestDelegatePrevResultAdaptsIpvlanInterfaceAssumptions(t *testing.T) {
	args := &skel.CmdArgs{IfName: "eth0", Netns: "/var/run/netns/pod", StdinData: []byte(`{`)}
	result := &current.Result{
		CNIVersion: "1.0.0",
		Interfaces: []*current.Interface{
			{Name: "host0", Sandbox: ""},
			{Name: "eth0", Sandbox: "/run/netns/pod"},
		},
		IPs: []*current.IPConfig{
			{Address: net.IPNet{IP: net.ParseIP("172.24.1.2").To4(), Mask: net.CIDRMask(24, 32)}, Interface: current.Int(1)},
			{Address: net.IPNet{IP: net.ParseIP("10.0.0.2").To4(), Mask: net.CIDRMask(24, 32)}, Interface: current.Int(0)},
		},
	}
	data, err := delegatePrevResult(args, result, 1)
	if err != nil {
		t.Fatal(err)
	}
	var got current.Result
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Interfaces) != 1 || got.Interfaces[0].Name != "eth0" || got.Interfaces[0].Sandbox != args.Netns ||
		len(got.IPs) != 1 || got.IPs[0].Address.IP.String() != "172.24.1.2" || got.IPs[0].Interface == nil || *got.IPs[0].Interface != 0 {
		t.Fatalf("delegate prevResult adaptation is wrong: %+v", got)
	}
	if string(args.StdinData) != "{" {
		t.Fatal("delegatePrevResult modified runtime input")
	}
}

func TestDelegatePrevResultPassesRawSingleInterfaceResult(t *testing.T) {
	raw := []byte(`{"cniVersion":"1.0.0","interfaces":[{"name":"eth0","sandbox":"/run/netns/pod"}],"ips":[],"unknown":{"large":9007199254740993}}`)
	args := &skel.CmdArgs{
		IfName:    "eth0",
		Netns:     "/run/netns/pod",
		StdinData: append([]byte(`{"prevResult":`), append(raw, '}')...),
	}
	result := &current.Result{
		CNIVersion: "1.0.0",
		Interfaces: []*current.Interface{{Name: "eth0", Sandbox: "/run/netns/pod"}},
	}
	data, err := delegatePrevResult(args, result, 0)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != string(raw) {
		t.Fatalf("single-interface prevResult was rewritten: %s", data)
	}
	if _, err := delegatePrevResult(&skel.CmdArgs{Netns: "/run/netns/pod", StdinData: []byte(`{}`)}, result, 0); err == nil || err.Error() != "runtime prevResult is missing" {
		t.Fatalf("missing runtime prevResult error = %v", err)
	}
}

func TestDelegatePrevResultAdaptsSingleInterfaceNetnsAlias(t *testing.T) {
	args := &skel.CmdArgs{IfName: "eth0", Netns: "/var/run/netns/pod", StdinData: []byte(`{`)}
	result := &current.Result{
		CNIVersion: "1.0.0",
		Interfaces: []*current.Interface{{Name: "eth0", Sandbox: "/run/netns/pod"}},
	}
	data, err := delegatePrevResult(args, result, 0)
	if err != nil {
		t.Fatal(err)
	}
	var got current.Result
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Interfaces) != 1 || got.Interfaces[0].Sandbox != args.Netns || result.Interfaces[0].Sandbox != "/run/netns/pod" {
		t.Fatalf("single-interface alias adaptation is wrong: got=%+v original=%+v", got, result)
	}
}

func TestRunDelegateCheckPassesPrevResultAndPropagatesFailure(t *testing.T) {
	dir := t.TempDir()
	plugin := filepath.Join(dir, "ipvlan")
	commandLog, inputLog := filepath.Join(dir, "command"), filepath.Join(dir, "input")
	t.Setenv("CNI_PATH", dir)
	t.Setenv("CHECK_COMMAND_LOG", commandLog)
	t.Setenv("CHECK_INPUT", inputLog)
	script := `#!/bin/sh
printf '%s\n' "$CNI_COMMAND" >"$CHECK_COMMAND_LOG"
cat >"$CHECK_INPUT"
exit 7
`
	if err := os.WriteFile(plugin, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	prev := []byte(`{"cniVersion":"1.0.0","interfaces":[{"name":"eth0"}],"ips":[]}`)
	data, err := delegateCheckConfig([]byte(`{"type":"ipvlan"}`), prev)
	if err != nil {
		t.Fatal(err)
	}
	state := &networkState{pluginType: "ipvlan", raw: []byte(`{"type":"ipvlan","keep":true}`)}
	before := append([]byte(nil), state.raw...)
	if err := runDelegateCheck(state, data); err == nil {
		t.Fatal("delegate CHECK failure was swallowed")
	}
	if string(state.raw) != string(before) {
		t.Fatal("delegate CHECK modified cached state")
	}
	if got, err := os.ReadFile(commandLog); err != nil || string(got) != "CHECK\n" {
		t.Fatalf("delegate command = %q, %v", got, err)
	}
	var config map[string]json.RawMessage
	input, err := os.ReadFile(inputLog)
	if err != nil || json.Unmarshal(input, &config) != nil {
		t.Fatalf("delegate stdin = %q, %v", input, err)
	}
	var result map[string]json.RawMessage
	if err := json.Unmarshal(config["prevResult"], &result); err != nil || len(result["interfaces"]) == 0 {
		t.Fatalf("delegate did not receive prevResult object: %s, %v", input, err)
	}
	if string(config["type"]) != `"ipvlan"` {
		t.Fatalf("delegate type = %s", config["type"])
	}
}

func TestSetPodDefaultRouteNormalizesResult(t *testing.T) {
	scope := int(netlink.SCOPE_LINK)
	result := &current.Result{
		IPs: []*current.IPConfig{{Gateway: net.ParseIP("172.24.1.1")}},
		Routes: []*types.Route{
			{Dst: net.IPNet{IP: net.ParseIP("10.0.0.0").To4(), Mask: net.CIDRMask(8, 32)}},
			{Dst: net.IPNet{IP: net.IPv4zero, Mask: net.CIDRMask(0, 32)}, GW: net.ParseIP("172.24.1.1")},
			{Dst: net.IPNet{IP: net.IPv4zero, Mask: net.CIDRMask(0, 32)}, Scope: &scope},
		},
	}
	setPodDefaultRoute(result)
	if result.IPs[0].Gateway != nil || len(result.Routes) != 2 || result.Routes[0].Dst.String() != "10.0.0.0/8" ||
		result.Routes[1].Dst.String() != "0.0.0.0/0" || result.Routes[1].GW != nil || result.Routes[1].Scope == nil || *result.Routes[1].Scope != scope {
		t.Fatalf("default route result was not normalized: %+v", result)
	}
}

func TestIsIPv4Default(t *testing.T) {
	for _, tc := range []struct {
		name string
		dst  *net.IPNet
		want bool
	}{
		{name: "nil netlink default", want: true},
		{name: "explicit IPv4 default", dst: &net.IPNet{IP: net.IPv4zero, Mask: net.CIDRMask(0, 32)}, want: true},
		{name: "specific IPv4", dst: &net.IPNet{IP: net.ParseIP("10.0.0.0").To4(), Mask: net.CIDRMask(8, 32)}},
		{name: "IPv6 default", dst: &net.IPNet{IP: net.IPv6zero, Mask: net.CIDRMask(0, 128)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := isIPv4Default(tc.dst); got != tc.want {
				t.Fatalf("isIPv4Default(%v) = %v, want %v", tc.dst, got, tc.want)
			}
		})
	}
}

func TestFindExpectedAddressValidatesInterfaceOwnership(t *testing.T) {
	n, err := ns.GetNS("/proc/self/ns/net")
	if err != nil {
		t.Skipf("cannot open current netns: %v", err)
	}
	defer n.Close()
	var target unix.Stat_t
	if err := unix.Fstat(int(n.Fd()), &target); err != nil {
		t.Fatal(err)
	}
	args := &skel.CmdArgs{IfName: "eth0"}
	iface := &current.Interface{Name: "eth0", Sandbox: "/proc/self/ns/net"}
	config := &current.IPConfig{
		Address:   net.IPNet{IP: net.ParseIP("172.24.1.2").To4(), Mask: net.CIDRMask(24, 32)},
		Interface: current.Int(0),
	}
	result := &current.Result{Interfaces: []*current.Interface{iface}, IPs: []*current.IPConfig{config}}
	_, got, err := findExpectedAddress(args, result, &target)
	if err != nil || got.ip.String() != "172.24.1.2" || got.prefix != 24 {
		t.Fatalf("findExpectedAddress = %+v, %v", got, err)
	}

	config.Interface = current.Int(2)
	if _, _, err := findExpectedAddress(args, result, &target); err == nil {
		t.Fatal("out-of-range interface index accepted")
	}
	config.Interface = nil
	result.Interfaces = append(result.Interfaces, &current.Interface{Name: "other", Sandbox: "/proc/self/ns/net"})
	if _, _, err := findExpectedAddress(args, result, &target); err == nil {
		t.Fatal("ambiguous missing interface index accepted")
	}
	config.Interface = current.Int(0)
	result.IPs = append(result.IPs, &current.IPConfig{Address: net.IPNet{IP: net.ParseIP("172.24.1.3").To4(), Mask: net.CIDRMask(24, 32)}, Interface: current.Int(0)})
	if _, _, err := findExpectedAddress(args, result, &target); err == nil {
		t.Fatal("two IPv4 addresses on the target interface accepted")
	}
	result.IPs = result.IPs[:1]
	result.IPs = append(result.IPs, &current.IPConfig{Address: net.IPNet{IP: net.ParseIP("172.24.1.3").To4(), Mask: net.CIDRMask(24, 32)}, Interface: current.Int(1)})
	if _, got, err := findExpectedAddress(args, result, &target); err != nil || got.ip.String() != "172.24.1.2" {
		t.Fatalf("legal extra indexed interface rejected: %+v, %v", got, err)
	}
}
