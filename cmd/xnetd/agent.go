// Modified for XNet.

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/zjp2000/xnet/internal/datapath"
	"github.com/zjp2000/xnet/internal/kube"
	"github.com/zjp2000/xnet/internal/subnet"
)

func run(ctx context.Context) (err error) {
	fmt.Println("XNet v0.1")

	var conf subnet.Config
	if err := parseArg(&conf); err != nil {
		return err
	}

	var configured bool
	var installed []string
	defer func() {
		if errors.Is(err, context.Canceled) {
			err = nil
		}
		if configured {
			err = errors.Join(err, removeFile(*argSubnetFile), datapath.Clean())
		}
		for _, path := range installed {
			err = errors.Join(err, removeFile(path))
		}
	}()

	apply := func(nodeCIDR string) error {
		if ctx.Err() != nil || nodeCIDR == conf.NodeCIDR {
			return nil
		}
		conf.NodeCIDR = nodeCIDR
		_, _, nodeAddr, _, _, err := subnet.NetworkInfo(&conf)
		if err != nil {
			return err
		}
		serviceNet, err := subnet.ParseIPv4CIDR("serviceCIDR", conf.ServiceCIDR)
		if err != nil {
			return err
		}
		// The old subnet file must not advertise a device we are about to rebuild.
		if err := removeFile(*argSubnetFile); err != nil {
			return err
		}
		if err := datapath.UpdateXNetDev(conf, nodeAddr, serviceNet); err != nil {
			return err
		}
		firstApply := !configured
		configured = true
		if err := subnet.WriteConf(*argSubnetFile, conf); err != nil {
			return fmt.Errorf("publish subnet file %q: %w", *argSubnetFile, err)
		}
		if firstApply {
			installed, err = installFiles()
			if err != nil {
				return err
			}
		}
		fmt.Printf("Published %s: podCIDR=%s serviceCIDR=%s nodeCIDR=%s %s/%s mode=%s\n",
			*argSubnetFile, conf.PodCIDR, conf.ServiceCIDR, conf.NodeCIDR,
			conf.Master.Type, conf.Master.Master, conf.Master.Mode)
		return nil
	}

	if *argPodCIDR != "" {
		conf.PodCIDR, conf.ServiceCIDR = *argPodCIDR, *argServiceCIDR
		if err := apply(*argNodeCIDR); err != nil {
			return err
		}
		<-ctx.Done()
		return nil
	}

	client, err := kube.GetClientSet(*argKubeconfig)
	if err != nil {
		return fmt.Errorf("create Kubernetes client: %w", err)
	}
	cluster, err := kube.GetClusterCIDR(ctx, client)
	if err != nil {
		return err
	}
	conf.PodCIDR, conf.ServiceCIDR = cluster.Networking.PodSubnet, cluster.Networking.ServiceSubnet

	nodeName, err := os.Hostname()
	if err != nil {
		return fmt.Errorf("read node hostname: %w", err)
	}
	return kube.WatchNodeCIDR(ctx, client, nodeName, apply)
}

func installFiles() ([]string, error) {
	var installed []string
	for pair := range strings.SplitSeq(os.Getenv("XNET_FILES_TO_COPY_ON_BOOT"), ",") {
		if pair == "" {
			continue
		}
		src, dst, ok := strings.Cut(pair, ":")
		if !ok || src == "" || dst == "" {
			return installed, fmt.Errorf("invalid XNET_FILES_TO_COPY_ON_BOOT entry %q", pair)
		}
		data, err := os.ReadFile(src)
		if err != nil {
			return installed, err
		}
		if err := removeFile(dst); err != nil {
			return installed, err
		}
		installed = append(installed, dst)
		if err := os.WriteFile(dst, data, 0755); err != nil {
			return installed, err
		}
	}
	return installed, nil
}

func removeFile(path string) error {
	// Unlink refuses directories, even when an invalid file path names an empty one.
	if err := unix.Unlink(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return &os.PathError{Op: "unlink", Path: path, Err: err}
	}
	return nil
}
