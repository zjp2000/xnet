package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/containernetworking/cni/pkg/skel"
)

func TestDelKeepsCacheOnDelegateFailure(t *testing.T) {
	dir := t.TempDir()
	plugin := filepath.Join(dir, "test-delegate")
	t.Setenv("CNI_PATH", dir)
	if err := os.WriteFile(plugin, []byte("#!/bin/sh\nexit 1\n"), 0755); err != nil {
		t.Fatal(err)
	}
	cache, err := saveContNetConf("test-container", dir, []byte(`{"cniVersion":"1.0.0","name":"test","type":"test-delegate"}`))
	if err != nil {
		t.Fatal(err)
	}
	args := &skel.CmdArgs{ContainerID: "test-container", IfName: "eth0", StdinData: fmt.Appendf(nil, `{"cniVersion":"1.0.0","name":"test","type":"xnet","dataDir":%q}`, dir)}
	if err := cmdDel(args); err == nil {
		t.Fatal("expected delegate DEL failure")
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
