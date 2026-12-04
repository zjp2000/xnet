package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/containernetworking/cni/pkg/skel"

	"github.com/zjp2000/xnet/internal/policy/endpoint"
)

func TestDelKeepsCacheOnDelegateFailure(t *testing.T) {
	dir := t.TempDir()
	plugin := filepath.Join(dir, "test-delegate")
	t.Setenv("CNI_PATH", dir)
	if err := os.WriteFile(plugin, []byte("#!/bin/sh\nexit 1\n"), 0755); err != nil {
		t.Fatal(err)
	}
	const containerID = "test-container"
	policyDir := t.TempDir()
	record := endpoint.RecordName(containerID, endpoint.Endpoint{Namespace: "demo", Name: "web"})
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
	args := &skel.CmdArgs{ContainerID: containerID, IfName: "eth0", StdinData: fmt.Appendf(nil, `{"cniVersion":"1.0.0","name":"test","type":"xnet","dataDir":%q}`, dir)}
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
}
