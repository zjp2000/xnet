package main

import (
	"flag"
	"os"
	"strings"
	"testing"

	"k8s.io/klog/v2"

	"github.com/zjp2000/xnet/internal/subnet"
)

func TestParseOptionsKeepsFlagsLocal(t *testing.T) {
	opts, err := parseOptions([]string{"-master-interface=eth0", "--subnet-file=/tmp/custom.json"})
	if err != nil {
		t.Fatal(err)
	}
	if opts.Config.MasterInterface != "eth0" || opts.SubnetFile != "/tmp/custom.json" {
		t.Fatalf("explicit flags not parsed: %+v", opts)
	}

	defaults, err := parseOptions(nil)
	if err != nil {
		t.Fatal(err)
	}
	if defaults.SubnetFile != subnet.DefaultFile || defaults.Config.MasterInterface != "" || !defaults.NetworkPolicy {
		t.Fatalf("unexpected defaults: %+v", defaults)
	}
}

func TestInstallCNIOptIn(t *testing.T) {
	for _, tc := range []struct {
		name, value          string
		unset, want, invalid bool
	}{
		{name: "default off", unset: true},
		{name: "explicit off", value: "false"},
		{name: "explicit on", value: "true", want: true},
		{name: "empty", invalid: true},
		{name: "invalid", value: "maybe", invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XNET_INSTALL_CNI", tc.value)
			if tc.unset {
				if err := os.Unsetenv("XNET_INSTALL_CNI"); err != nil {
					t.Fatal(err)
				}
			}
			for _, args := range [][]string{nil, {"-pod-cidr=172.24.0.0/16"}} {
				opts, err := parseOptions(args)
				if tc.invalid {
					if err == nil || !strings.Contains(err.Error(), "XNET_INSTALL_CNI") {
						t.Fatalf("expected an invalid XNET_INSTALL_CNI error, got %v", err)
					}
				} else if err != nil || opts.InstallCNI != tc.want {
					t.Fatalf("InstallCNI = %t, err = %v; want %t", opts.InstallCNI, err, tc.want)
				}
			}
		})
	}
}

func TestParseOptionsRejectsUnknownFlags(t *testing.T) {
	if _, err := parseOptions([]string{"-unknown=value"}); err == nil {
		t.Fatal("accepted unknown flag")
	}
}

func TestPolicyDefaultsByMode(t *testing.T) {
	for _, mode := range []string{"kubernetes", "standalone"} {
		for _, policy := range []string{"default", "true", "false"} {
			t.Run(mode+"/"+policy, func(t *testing.T) {
				args := []string{"-master-interface=eth0", "-subnet-file=/run/xnet/subnet.json"}
				if mode == "standalone" {
					args = append(args, "-pod-cidr=172.24.0.0/16", "-node-cidr=172.24.1.0/24", "-service-cidr=10.96.0.0/12")
				}
				if policy != "default" {
					args = append(args, "-network-policy="+policy)
				}
				opts, err := parseOptions(args)
				if err != nil {
					t.Fatal(err)
				}
				err = opts.ValidateAndDefault()
				if mode == "standalone" && policy == "true" {
					if err == nil {
						t.Fatal("accepted NetworkPolicy in Standalone")
					}
					return
				}
				want := mode == "kubernetes" && policy != "false"
				if err != nil || opts.NetworkPolicy != want || (opts.Config.PolicyDir != "") != want {
					t.Fatalf("unexpected policy configuration: %+v, %v", opts, err)
				}
			})
		}
	}
}

func TestParseOptionsSetsLogVerbosity(t *testing.T) {
	flags := flag.NewFlagSet("klog", flag.ContinueOnError)
	klog.InitFlags(flags)
	verbosity := flags.Lookup("v").Value
	original := verbosity.String()
	t.Cleanup(func() {
		if err := verbosity.Set(original); err != nil {
			t.Error(err)
		}
	})

	if _, err := parseOptions([]string{"-v=2"}); err != nil {
		t.Fatal(err)
	}
	if !klog.V(2).Enabled() || klog.V(3).Enabled() {
		t.Fatal("-v=2 should enable level 2 but not level 3")
	}
}
