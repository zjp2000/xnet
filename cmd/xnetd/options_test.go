package main

import (
	"flag"
	"testing"

	"k8s.io/klog/v2"

	"github.com/zjp2000/xnet/internal/subnet"
)

func TestParseOptionsKeepsFlagsLocal(t *testing.T) {
	opts, err := parseOptions([]string{"-stick-cni-master=eth0", "--subnet-file=/tmp/custom.json"})
	if err != nil {
		t.Fatal(err)
	}
	if opts.Config.Master.Master != "eth0" || opts.SubnetFile != "/tmp/custom.json" {
		t.Fatalf("explicit flags not parsed: %+v", opts)
	}

	defaults, err := parseOptions(nil)
	if err != nil {
		t.Fatal(err)
	}
	if defaults.SubnetFile != subnet.DefaultFile || defaults.Config.Master.Master != "" ||
		defaults.Config.Master.Type != "macvlan" || defaults.Config.Master.Mode != "bridge" {
		t.Fatalf("unexpected defaults: %+v", defaults)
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
