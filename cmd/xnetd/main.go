package main

import (
	"context"
	"errors"
	"flag"
	"os"
	"os/signal"
	"syscall"

	"k8s.io/klog/v2"

	"github.com/zjp2000/xnet/internal/agent"
)

func main() {
	opts, err := parseOptions(os.Args[1:])
	if err == flag.ErrHelp {
		return
	}
	if err != nil {
		klog.ErrorS(err, "Invalid XNet startup options")
		os.Exit(2)
	}
	defer klog.Flush()
	klog.InfoS("Starting XNet agent", "version", "v0.1")
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGHUP, syscall.SIGINT, syscall.SIGTERM, syscall.SIGQUIT)
	err = agent.Run(ctx, opts)
	stop()
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return
		}
		klog.ErrorS(err, "XNet agent failed")
		klog.Flush()
		os.Exit(1)
	}
}
