package main

import (
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/containernetworking/cni/pkg/skel"
	current "github.com/containernetworking/cni/pkg/types/100"

	"github.com/zjp2000/xnet/internal/policy/endpoint"
	"github.com/zjp2000/xnet/internal/subnet"
)

func TestDelKeepsCacheOnDelegateFailure(t *testing.T) {
	dir := t.TempDir()
	plugin := filepath.Join(dir, "test-delegate")
	t.Setenv("CNI_PATH", dir)
	delLog := filepath.Join(dir, "del.log")
	t.Setenv("DEL_LOG", delLog)
	if err := os.WriteFile(plugin, []byte("#!/bin/sh\ntouch \"$DEL_LOG\"\nexit 1\n"), 0755); err != nil {
		t.Fatal(err)
	}
	const containerID = "test-container"
	policyDir := t.TempDir()
	record, err := endpoint.RecordName(containerID, endpoint.Endpoint{Namespace: "demo", Name: "web", UID: "uid"})
	if err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{".json", ".ready"} {
		if err := os.WriteFile(filepath.Join(policyDir, record+suffix), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	raw := fmt.Appendf(nil,
		`{"cniVersion":"1.0.0","name":"test","type":"test-delegate","xnetPolicyDir":%q,"xnetPolicyRecord":%q}`, policyDir, record)
	state, err := parseState(statePath(containerID, dir), raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := saveState(state); err != nil {
		t.Fatal(err)
	}
	cache := state.path
	args := &skel.CmdArgs{ContainerID: containerID, IfName: "eth0", StdinData: fmt.Appendf(nil, `{"cniVersion":"1.0.0","name":"test","type":"xnet","dataDir":%q,"subnetFile":%q}`, dir, filepath.Join(dir, "missing-subnet.json"))}
	// A missing record name must not skip Endpoint removal or release the IP.
	cached, err := os.ReadFile(cache)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cache, []byte(strings.Replace(string(cached), record, "", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	if err := cmdDel(args); err == nil || !strings.Contains(err.Error(), "policy directory and record must be set together") {
		t.Fatalf("expected missing record name error, got %v", err)
	}
	if _, err := os.Stat(delLog); !os.IsNotExist(err) {
		t.Fatalf("delegate ran with missing record name: %v", err)
	}
	if _, err := os.Stat(cache); err != nil {
		t.Fatalf("cache lost with missing record name: %v", err)
	}
	if err := os.WriteFile(cache, cached, 0600); err != nil {
		t.Fatal(err)
	}
	// A non-empty directory at the record path makes Forget fail even as root.
	recordPath := filepath.Join(policyDir, record+".ready")
	if err := os.Remove(recordPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(recordPath, 0700); err != nil {
		t.Fatal(err)
	}
	blocker := filepath.Join(recordPath, "blocker")
	if err := os.WriteFile(blocker, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := cmdDel(args); err == nil {
		t.Fatal("expected endpoint cleanup failure")
	}
	if _, err := os.Stat(delLog); !os.IsNotExist(err) {
		t.Fatalf("delegate must not run after endpoint cleanup failure: %v", err)
	}
	if _, err := os.Stat(cache); err != nil {
		t.Fatalf("cache lost after endpoint cleanup failure: %v", err)
	}
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	if err := cmdDel(args); err == nil {
		t.Fatal("expected delegate DEL failure")
	}
	if files, err := os.ReadDir(policyDir); err != nil || len(files) != 0 {
		t.Fatalf("DEL without Pod args must clean policy files even if delegate DEL fails: %v, %v", files, err)
	}
	if _, err := os.Stat(cache); err != nil {
		t.Fatalf("cache was lost after DEL failure: %v", err)
	}
	if err := os.WriteFile(plugin, []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := cmdDel(args); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(cache); !os.IsNotExist(err) {
		t.Fatalf("cache remains after DEL success: %v", err)
	}
	if err := cmdDel(args); err != nil {
		t.Fatalf("repeated DEL: %v", err)
	}
}

func TestAddConfigAndStateSaveFailuresDoNotInvokeDelegate(t *testing.T) {
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	pluginDir := filepath.Join(dir, "plugins")
	if err := os.Mkdir(pluginDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, "ipvlan"), []byte(`#!/bin/sh
echo called >> "$CALL_LOG"
`), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CNI_PATH", pluginDir)
	t.Setenv("CALL_LOG", calls)
	if err := cmdAdd(&skel.CmdArgs{ContainerID: "bad-config", StdinData: []byte("{")}); err == nil {
		t.Fatal("invalid configuration accepted")
	}

	subnetFile := filepath.Join(dir, "subnet.json")
	if err := subnet.WriteConf(subnetFile, subnet.Config{
		PodCIDR: "172.24.0.0/16", NodeCIDR: "172.24.1.0/24", ServiceCIDR: "10.96.0.0/12", MasterInterface: "eth0",
	}); err != nil {
		t.Fatal(err)
	}
	blockedDir := filepath.Join("/proc", "xnet-state-"+filepath.Base(dir))
	args := &skel.CmdArgs{ContainerID: "save-failure", StdinData: fmt.Appendf(nil,
		`{"cniVersion":"1.0.0","name":"test","type":"xnet","dataDir":%q,"subnetFile":%q}`, blockedDir, subnetFile)}
	if err := cmdAdd(args); err == nil || !strings.Contains(err.Error(), "save CNI state") {
		t.Fatalf("state save error = %v", err)
	}
	if _, err := os.Stat(calls); !os.IsNotExist(err) {
		t.Fatalf("delegate invoked before state save: %v", err)
	}
}

func TestAddDelegateFailuresRollbackExactlyOnce(t *testing.T) {
	for _, tc := range []struct {
		name      string
		addResult string
	}{
		{name: "delegate failure"},
		{name: "invalid result", addResult: "{"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args, dir, marker, calls := addFailureFixture(t, false, tc.addResult)
			if err := cmdAdd(args); err == nil {
				t.Fatal("ADD succeeded unexpectedly")
			}
			if got, want := strings.TrimSpace(readFile(t, calls)), "ADD\nDEL"; got != want {
				t.Fatalf("delegate calls = %q, want %q", got, want)
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatalf("allocation marker remains after rollback: %v", err)
			}
			if _, err := os.Stat(statePath(args.ContainerID, filepath.Join(dir, "cache"))); !os.IsNotExist(err) {
				t.Fatalf("cache remains after successful rollback: %v", err)
			}
		})
	}
}

func TestAddRejectsMultipleIPv4BeforeRouteConfiguration(t *testing.T) {
	args, dir, marker, calls := addFailureFixture(t, false, `{"cniVersion":"1.0.0","ips":[{"address":"172.24.1.2/24"},{"address":"172.24.1.3/24"}]}`)
	err := cmdAdd(args)
	if err == nil || !strings.Contains(err.Error(), "validate delegate ADD result") || !strings.Contains(err.Error(), "returned 2") {
		t.Fatalf("ADD error = %v, want delegate address-count validation", err)
	}
	if strings.Contains(err.Error(), "configure Pod default route") {
		t.Fatalf("ADD reached route configuration: %v", err)
	}
	if got, want := strings.TrimSpace(readFile(t, calls)), "ADD\nDEL"; got != want {
		t.Fatalf("delegate calls = %q, want %q", got, want)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("allocation marker remains after rollback: %v", err)
	}
	if _, err := os.Stat(statePath(args.ContainerID, filepath.Join(dir, "cache"))); !os.IsNotExist(err) {
		t.Fatalf("cache remains after rollback: %v", err)
	}
}

func TestValidateAddResult(t *testing.T) {
	ipConfig := func(ip net.IP, mask net.IPMask) *current.IPConfig {
		return &current.IPConfig{Address: net.IPNet{IP: ip, Mask: mask}}
	}
	validIP := net.ParseIP("172.24.1.2").To4()
	tests := []struct {
		name    string
		result  *current.Result
		want    netip.Addr
		wantErr bool
	}{
		{name: "nil result", wantErr: true},
		{name: "empty list", result: &current.Result{}, wantErr: true},
		{name: "nil entry", result: &current.Result{IPs: []*current.IPConfig{nil}}, wantErr: true},
		{name: "two legal IPv4", result: &current.Result{IPs: []*current.IPConfig{
			ipConfig(validIP, net.CIDRMask(24, 32)), ipConfig(net.ParseIP("172.24.1.3").To4(), net.CIDRMask(24, 32)),
		}}, wantErr: true},
		{name: "IPv4 and IPv6", result: &current.Result{IPs: []*current.IPConfig{
			ipConfig(validIP, net.CIDRMask(24, 32)), ipConfig(net.ParseIP("2001:db8::2"), net.CIDRMask(64, 128)),
		}}, wantErr: true},
		{name: "single IPv6", result: &current.Result{IPs: []*current.IPConfig{
			ipConfig(net.ParseIP("2001:db8::2"), net.CIDRMask(64, 128)),
		}}, wantErr: true},
		{name: "empty IP", result: &current.Result{IPs: []*current.IPConfig{
			ipConfig(nil, net.CIDRMask(24, 32)),
		}}, wantErr: true},
		{name: "non-contiguous mask", result: &current.Result{IPs: []*current.IPConfig{
			ipConfig(validIP, net.IPMask{255, 0, 255, 0}),
		}}, wantErr: true},
		{name: "mask wider than IPv4", result: &current.Result{IPs: []*current.IPConfig{
			ipConfig(validIP, net.CIDRMask(24, 128)),
		}}, wantErr: true},
		{name: "normal IPv4", result: &current.Result{IPs: []*current.IPConfig{
			ipConfig(validIP, net.CIDRMask(24, 32)),
		}}, want: netip.MustParseAddr("172.24.1.2")},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := validateAddResult(tc.result)
			if tc.wantErr {
				if err == nil {
					t.Fatal("validateAddResult accepted invalid result")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !got.Is4() || got != tc.want {
				t.Fatalf("validateAddResult = %v, want IPv4 %v", got, tc.want)
			}
		})
	}
}

func TestAddAndRollbackFailurePreservesCacheForDelRetry(t *testing.T) {
	args, dir, marker, calls := addFailureFixture(t, true, "")
	err := cmdAdd(args)
	if err == nil || !strings.Contains(err.Error(), "ADD failed") || !strings.Contains(err.Error(), "DEL failed") {
		t.Fatalf("ADD/rollback errors not both preserved: %v", err)
	}
	cache := statePath(args.ContainerID, filepath.Join(dir, "cache"))
	if _, err := os.Stat(cache); err != nil {
		t.Fatalf("cache not retained after failed rollback: %v", err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("allocation marker not retained for retry: %v", err)
	}
	if got := strings.TrimSpace(readFile(t, calls)); got != "ADD\nDEL" {
		t.Fatalf("delegate calls = %q", got)
	}
	if err := os.WriteFile(filepath.Join(dir, "ipvlan"), []byte(`#!/bin/sh
case "$CNI_COMMAND" in DEL) echo DEL >> "$CALL_LOG"; rm -f "$ALLOC_MARKER";; *) exit 2;; esac
`), 0755); err != nil {
		t.Fatal(err)
	}
	if err := cmdDel(args); err != nil {
		t.Fatalf("retry DEL: %v", err)
	}
	if _, err := os.Stat(cache); !os.IsNotExist(err) {
		t.Fatalf("cache remains after successful retry: %v", err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("allocation marker remains after successful retry: %v", err)
	}
}

func TestTeardownReportsCacheRemovalAfterDelegateDel(t *testing.T) {
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	if err := os.WriteFile(filepath.Join(dir, "fake"), []byte(`#!/bin/sh
printf '%s\n' "$CNI_COMMAND" >>"$CALL_LOG"
`), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CNI_PATH", dir)
	t.Setenv("CALL_LOG", calls)
	cache := filepath.Join(dir, "cache")
	if err := os.Mkdir(cache, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cache, "keep"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	state := &networkState{path: cache, pluginType: "fake", raw: []byte(`{"type":"fake"}`)}
	err := teardown(&skel.CmdArgs{ContainerID: "id"}, state)
	if err == nil || !strings.Contains(err.Error(), "network released but CNI cache removal failed") {
		t.Fatalf("teardown error = %v", err)
	}
	if got := strings.TrimSpace(readFile(t, calls)); got != "DEL" {
		t.Fatalf("delegate command = %q", got)
	}
	if _, err := os.Stat(filepath.Join(cache, "keep")); err != nil {
		t.Fatalf("cache failure removed retained state: %v", err)
	}
}

func TestAddRejectsExistingStateWithoutReplacingIt(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")
	state, err := parseState(statePath("same", cacheDir), []byte(`{"type":"test-delegate","xnetExtension":{"keep":true}}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := saveState(state); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(state.path)
	if err != nil {
		t.Fatal(err)
	}
	calls := filepath.Join(dir, "calls")
	t.Setenv("CNI_PATH", dir)
	if err := os.WriteFile(filepath.Join(dir, "ipvlan"), []byte(`#!/bin/sh
echo called >> "$CALL_LOG"
`), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CALL_LOG", calls)
	args := &skel.CmdArgs{ContainerID: "same", StdinData: fmt.Appendf(nil,
		`{"cniVersion":"1.0.0","name":"test","type":"xnet","dataDir":%q,"subnetFile":%q}`, cacheDir, filepath.Join(dir, "missing-subnet"))}
	if err := cmdAdd(args); err == nil || !strings.Contains(err.Error(), "previous DEL") {
		t.Fatalf("ADD error = %v, want stale-state rejection", err)
	}
	after, err := os.ReadFile(state.path)
	if err != nil || string(after) != string(before) {
		t.Fatalf("existing state changed: %v", err)
	}
	if _, err := os.Stat(calls); !os.IsNotExist(err) {
		t.Fatalf("delegate called before stale-state rejection: %v", err)
	}
	files, err := os.ReadDir(cacheDir)
	if err != nil || len(files) != 1 {
		t.Fatalf("unexpected cache/temp files: %v, %v", files, err)
	}
}

func addFailureFixture(t *testing.T, failDel bool, addResult string) (*skel.CmdArgs, string, string, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("CNI_PATH", dir)
	marker, calls := filepath.Join(dir, "allocated"), filepath.Join(dir, "calls")
	t.Setenv("ALLOC_MARKER", marker)
	t.Setenv("CALL_LOG", calls)
	t.Setenv("ADD_RESULT", addResult)
	del := `rm -f "$ALLOC_MARKER"`
	if failDel {
		del = `echo 'DEL failed' >&2; exit 1`
	}
	script := `#!/bin/sh
case "$CNI_COMMAND" in
  ADD) echo ADD >> "$CALL_LOG"; touch "$ALLOC_MARKER"; if [ -n "$ADD_RESULT" ]; then printf '%s\n' "$ADD_RESULT"; else echo 'ADD failed' >&2; exit 1; fi;;
  DEL) echo DEL >> "$CALL_LOG"; ` + del + `;;
  *) exit 2;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "ipvlan"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	subnetFile := filepath.Join(dir, "subnet.json")
	if err := subnet.WriteConf(subnetFile, subnet.Config{
		PodCIDR: "172.24.0.0/16", NodeCIDR: "172.24.1.0/24", ServiceCIDR: "10.96.0.0/12", MasterInterface: "eth0",
	}); err != nil {
		t.Fatal(err)
	}
	args := &skel.CmdArgs{ContainerID: "failure-test", IfName: "eth0", Netns: filepath.Join(dir, "missing-netns"),
		StdinData: fmt.Appendf(nil, `{"cniVersion":"1.0.0","name":"test","type":"xnet","dataDir":%q,"subnetFile":%q}`, filepath.Join(dir, "cache"), subnetFile)}
	return args, dir, marker, calls
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestAddRollsBackOnDefaultRouteFailure(t *testing.T) {
	for _, failDel := range []bool{false, true} {
		t.Run(fmt.Sprintf("failDel=%v", failDel), func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("CNI_PATH", dir)
			t.Setenv("DEL_LOG", filepath.Join(dir, "del.log"))
			// Return a successful ADD result without creating a real link.
			delExit := "0"
			if failDel {
				delExit = "1"
			}
			script := `#!/bin/sh
case "$CNI_COMMAND" in
  ADD) echo '{"cniVersion":"1.0.0","ips":[{"address":"172.24.1.2/24","gateway":"172.24.1.1"}]}' ;;
  DEL) echo del > "$DEL_LOG"; exit ` + delExit + ` ;;
  *) exit 2 ;;
esac
`
			if err := os.WriteFile(filepath.Join(dir, "ipvlan"), []byte(script), 0755); err != nil {
				t.Fatal(err)
			}
			subnetFile := filepath.Join(dir, "subnet.json")
			if err := subnet.WriteConf(subnetFile, subnet.Config{
				PodCIDR: "172.24.0.0/16", NodeCIDR: "172.24.1.0/24",
				ServiceCIDR: "10.96.0.0/12", MasterInterface: "eth0",
			}); err != nil {
				t.Fatal(err)
			}
			cacheDir := filepath.Join(dir, "cache")
			args := &skel.CmdArgs{
				ContainerID: "test-container", IfName: "eth0", Netns: filepath.Join(dir, "missing-netns"),
				StdinData: fmt.Appendf(nil, `{"cniVersion":"1.0.0","name":"test","type":"xnet","dataDir":%q,"subnetFile":%q}`, cacheDir, subnetFile),
			}
			if err := cmdAdd(args); err == nil || !strings.Contains(err.Error(), "configure Pod default route") {
				t.Fatalf("ADD error = %v, want default route failure", err)
			}
			if _, err := os.Stat(filepath.Join(dir, "del.log")); err != nil {
				t.Fatalf("rollback did not call DEL: %v", err)
			}
			_, err := os.Stat(filepath.Join(cacheDir, args.ContainerID))
			if (failDel && err != nil) || (!failDel && !os.IsNotExist(err)) {
				t.Fatalf("cache stat = %v, DEL failed = %v", err, failDel)
			}
		})
	}
}
