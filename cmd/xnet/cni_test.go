package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/containernetworking/cni/pkg/skel"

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
	cache, err := saveContNetConf(containerID, dir, fmt.Appendf(nil,
		`{"cniVersion":"1.0.0","name":"test","type":"test-delegate","xnetPolicyDir":%q,"xnetPolicyRecord":%q}`, policyDir, record))
	if err != nil {
		t.Fatal(err)
	}
	args := &skel.CmdArgs{ContainerID: containerID, IfName: "eth0", StdinData: fmt.Appendf(nil, `{"cniVersion":"1.0.0","name":"test","type":"xnet","dataDir":%q,"subnetFile":%q}`, dir, filepath.Join(dir, "missing-subnet.json"))}
	// A missing record name must not skip Endpoint removal or release the IP.
	cached, err := os.ReadFile(cache)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cache, []byte(strings.Replace(string(cached), record, "", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	if err := cmdDel(args); err == nil || !strings.Contains(err.Error(), "invalid NetworkPolicy record name") {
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
