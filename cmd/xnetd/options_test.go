package main

import (
	"testing"

	"k8s.io/klog/v2"

	"github.com/zjp2000/xnet/internal/subnet"
)

func TestParseOptionsKeepsFlagsLocal(t *testing.T) {
	opts, err := parseOptions([]string{"-stick-cni-master=eth0", "--subnet-file=/tmp/custom.json"})
	if err != nil {
		t.Fatal(err)
	}
	if opts.config.Master.Master != "eth0" || opts.subnetFile != "/tmp/custom.json" {
		t.Fatalf("explicit flags not parsed: %+v", opts)
	}

	defaults, err := parseOptions(nil)
	if err != nil {
		t.Fatal(err)
	}
	if defaults.subnetFile != subnet.DefaultFile || defaults.config.Master.Master != "" ||
		defaults.config.Master.Type != "macvlan" || defaults.config.Master.Mode != "bridge" {
		t.Fatalf("unexpected defaults: %+v", defaults)
	}
}

func TestParseOptionsSetsLogVerbosity(t *testing.T) {
	defer klog.CaptureState().Restore()

	if _, err := parseOptions([]string{"-v=2"}); err != nil {
		t.Fatal(err)
	}
	if !klog.V(2).Enabled() || klog.V(3).Enabled() {
		t.Fatal("-v=2 should enable level 2 but not level 3")
	}
}
