package main

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	apiv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/zjp2000/xnet/internal/subnet"
)

func TestNodeNetworks(t *testing.T) {
	nodes := []*apiv1.Node{
		{ObjectMeta: metav1.ObjectMeta{Name: "local"}, Spec: apiv1.NodeSpec{PodCIDR: "172.24.0.0/24"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "remote"}, Spec: apiv1.NodeSpec{PodCIDR: "172.24.1.0/24"}, Status: apiv1.NodeStatus{Addresses: []apiv1.NodeAddress{
			{Type: apiv1.NodeExternalIP, Address: "203.0.113.1"},
			{Type: apiv1.NodeInternalIP, Address: "2001:db8::1"},
			{Type: apiv1.NodeInternalIP, Address: "192.168.20.102"},
		}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "pending"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "no-address"}, Spec: apiv1.NodeSpec{PodCIDR: "172.24.2.0/24"}},
	}
	cidr, peers, err := nodeNetworks("local", nodes)
	if err != nil || cidr != "172.24.0.0/24" || len(peers) != 1 || peers[0].CIDR != "172.24.1.0/24" || !peers[0].IP.Equal(net.ParseIP("192.168.20.102")) {
		t.Fatalf("cidr=%s peers=%v err=%v", cidr, peers, err)
	}
	if _, _, err := nodeNetworks("missing", nodes); err == nil {
		t.Fatal("expected error for missing local node")
	}
}

func TestSyncConfiguredNode(t *testing.T) {
	const current = "172.24.0.0/24"
	const changed = "172.24.1.0/24"
	for _, tt := range []struct {
		name, mode, nodeCIDR, wantErr string
	}{
		{"l2 unchanged", "l2", current, ""},
		{"l2 changed", "l2", changed, `PodCIDR changed from "172.24.0.0/24" to "172.24.1.0/24"`},
		{"l2 lost", "l2", "", "local node lost its PodCIDR"},
		{"l3s unchanged syncs routes", "l3s", current, "find host-gw master"},
		{"l3s changed", "l3s", changed, "local node PodCIDR changed"},
		{"l3s lost", "l3s", "", "local node lost its PodCIDR"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			conf := subnet.Config{NodeCIDR: current}
			// The master cannot exist, so a route sync stops before modifying the host.
			conf.Master.Type, conf.Master.Mode, conf.Master.Master = "ipvlan", tt.mode, strings.Repeat("x", 256)
			err := syncConfiguredNode(conf, tt.nodeCIDR, nil)
			if tt.wantErr == "" && err != nil {
				t.Fatalf("syncConfiguredNode() = %v, want nil", err)
			}
			if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("syncConfiguredNode() = %v, want error containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestRunDoesNotPublishAfterFailedApply(t *testing.T) {
	for _, tt := range []struct {
		name, pod, service, wantErr string
		keepOld                     bool
	}{
		{"invalid pod CIDR", "bad", "172.23.0.0/24", "podCIDR must be", true},
		{"invalid service CIDR", "172.24.0.0/21", "::/64", "serviceCIDR must be", true},
		{"missing master", "172.24.0.0/21", "172.23.0.0/24", "find master device", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "subnet.json")
			if err := os.WriteFile(path, []byte("previous subnet config"), 0600); err != nil {
				t.Fatal(err)
			}

			// Linux cannot have an interface with this name, so the test cannot mutate it.
			opts, err := parseOptions([]string{"-stick-cni-master=" + strings.Repeat("x", 256),
				"-subnet-file=" + path, "-node-cidr=172.24.7.0/24",
				"-pod-cidr=" + tt.pod, "-service-cidr=" + tt.service})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if err := run(ctx, opts); err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("run error = %v, want %q", err, tt.wantErr)
			}
			data, err := os.ReadFile(path)
			if tt.keepOld {
				if err != nil || string(data) != "previous subnet config" {
					t.Fatalf("invalid input changed subnet file: %q, %v", data, err)
				}
			} else if !os.IsNotExist(err) {
				t.Fatalf("failed apply left a published subnet: %q, %v", data, err)
			}
		})
	}
}
