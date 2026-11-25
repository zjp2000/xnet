package main

import (
	"context"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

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

			oldFlags, oldArgs := flag.CommandLine, os.Args
			t.Cleanup(func() { flag.CommandLine, os.Args = oldFlags, oldArgs })
			flag.CommandLine = flag.NewFlagSet("xnetd", flag.PanicOnError)
			// Linux cannot have an interface with this name, so the test cannot mutate it.
			os.Args = []string{"xnetd", "-stick-cni-master=" + strings.Repeat("x", 256),
				"-subnet-file=" + path, "-node-cidr=172.24.7.0/24",
				"-pod-cidr=" + tt.pod, "-service-cidr=" + tt.service}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if err := run(ctx); err == nil || !strings.Contains(err.Error(), tt.wantErr) {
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
