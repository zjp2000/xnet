package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"k8s.io/klog/v2"

	"github.com/zjp2000/xnet/internal/agent"
	"github.com/zjp2000/xnet/internal/datapath"
)

func main() { os.Exit(run(os.Args[1:], datapath.CleanHostGWRoutes)) }

func run(args []string, cleanup func() error) int {
	defer klog.Flush()
	if len(args) > 0 && args[0] == "cleanup-routes" {
		switch {
		case len(args) == 1:
			if err := cleanup(); err != nil {
				klog.ErrorS(err, "XNet Host-GW route cleanup failed")
				return 1
			}
			return 0
		case len(args) == 2 && (args[1] == "-h" || args[1] == "-help" || args[1] == "--help" || args[1] == "--h"):
			fmt.Fprintln(os.Stderr, "Usage: xnetd cleanup-routes\nDelete non-default IPv4 main routes with protocol 200 in the current network namespace.")
			return 0
		default:
			fmt.Fprintln(os.Stderr, "Usage: xnetd cleanup-routes (no arguments)")
			return 2
		}
	}
	opts, err := parseOptions(args)
	if err == flag.ErrHelp {
		return 0
	}
	if err != nil {
		klog.ErrorS(err, "Invalid XNet startup options")
		return 2
	}
	klog.InfoS("Starting XNet agent", "version", "v0.1")
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGHUP, syscall.SIGINT, syscall.SIGTERM, syscall.SIGQUIT)
	defer stop()
	if err := agent.Run(ctx, opts); err != nil && !errors.Is(err, context.Canceled) {
		klog.ErrorS(err, "XNet agent failed")
		return 1
	}
	return 0
}
