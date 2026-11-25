package main

import (
	"testing"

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
