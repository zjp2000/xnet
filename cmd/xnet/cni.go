package main

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"time"

	"github.com/containernetworking/cni/pkg/invoke"
	"github.com/containernetworking/cni/pkg/skel"
	"github.com/containernetworking/cni/pkg/types"
	current "github.com/containernetworking/cni/pkg/types/100"

	"github.com/zjp2000/xnet/internal/policy/endpoint"
	"github.com/zjp2000/xnet/internal/subnet"
)

func cmdAdd(args *skel.CmdArgs) (err error) {
	n, err := loadNetConf(args.StdinData)
	if err != nil {
		return err
	}
	if _, stateErr := loadState(args.ContainerID, n.DataDir); stateErr == nil {
		return fmt.Errorf("CNI state already exists for container %s; complete the previous DEL before ADD", args.ContainerID)
	} else if !errors.Is(stateErr, os.ErrNotExist) {
		return fmt.Errorf("check existing CNI state: %w", stateErr)
	}

	conf, err := subnet.ReadConf(n.SubnetFile)
	if err != nil {
		return fmt.Errorf("read subnet configuration: %w", err)
	}
	var ep endpoint.Endpoint
	var record string
	if conf.PolicyDir != "" {
		ep, err = policyEndpoint(args)
		if err != nil {
			return err
		}
		record, err = endpoint.RecordName(args.ContainerID, ep)
		if err != nil {
			return fmt.Errorf("build policy endpoint record: %w", err)
		}
	}
	delegateBytes, err := buildDelegateConfig(n, conf, conf.PolicyDir, record)
	if err != nil {
		return err
	}
	state, err := parseState(statePath(args.ContainerID, n.DataDir), delegateBytes)
	if err != nil {
		return fmt.Errorf("build CNI state: %w", err)
	}
	if err := saveState(state); err != nil {
		return fmt.Errorf("save CNI state: %w", err)
	}
	defer func() {
		if err != nil {
			if cleanupErr := teardown(args, state); cleanupErr != nil {
				err = errors.Join(err, fmt.Errorf("rollback ADD: %w", cleanupErr))
			}
		}
	}()

	delegated, err := invoke.DelegateAdd(context.Background(), state.pluginType, state.raw, nil)
	if err != nil {
		return fmt.Errorf("delegate ADD: %w", err)
	}
	result, err := current.NewResultFromResult(delegated)
	if err != nil {
		return fmt.Errorf("parse delegate ADD result: %w", err)
	}
	address, err := validateAddResult(result)
	if err != nil {
		return fmt.Errorf("validate delegate ADD result: %w", err)
	}
	if err := configurePodDefaultRoute(args, result); err != nil {
		return err
	}
	if state.policyDir != "" {
		if err := registerPolicyEndpoint(state.policyDir, state.policyRecord, ep, address); err != nil {
			return fmt.Errorf("register policy endpoint: %w", err)
		}
	}
	if err := types.PrintResult(result, n.CNIVersion); err != nil {
		return fmt.Errorf("print CNI ADD result: %w", err)
	}
	return nil
}

func validateAddResult(result *current.Result) (netip.Addr, error) {
	if result == nil {
		return netip.Addr{}, errors.New("delegate returned nil result")
	}
	if len(result.IPs) != 1 {
		return netip.Addr{}, fmt.Errorf("delegate returned %d IP configurations; expected exactly one IPv4 address", len(result.IPs))
	}
	ipc := result.IPs[0]
	if ipc == nil {
		return netip.Addr{}, errors.New("delegate returned a nil IPv4 configuration")
	}
	ip := ipc.Address.IP.To4()
	if ip == nil {
		return netip.Addr{}, errors.New("delegate returned a non-IPv4 address")
	}
	prefix, bits := ipc.Address.Mask.Size()
	if bits != 32 || prefix < 0 || prefix > 32 {
		return netip.Addr{}, fmt.Errorf("delegate returned an invalid IPv4 prefix: %d/%d", prefix, bits)
	}
	address, ok := netip.AddrFromSlice(ip)
	if !ok {
		return netip.Addr{}, errors.New("delegate returned an invalid IPv4 address")
	}
	return address, nil
}

func cmdDel(args *skel.CmdArgs) error {
	n, err := loadNetConf(args.StdinData)
	if err != nil {
		return err
	}
	state, err := loadState(args.ContainerID, n.DataDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	return teardown(args, state)
}

func teardown(args *skel.CmdArgs, state *networkState) error {
	if state.policyDir != "" {
		if err := endpoint.Forget(state.policyDir, args.ContainerID, state.policyRecord); err != nil {
			return fmt.Errorf("forget policy endpoint %s: %w", state.policyRecord, err)
		}
	}
	if err := invoke.DelegateDel(context.Background(), state.pluginType, state.raw, nil); err != nil {
		return fmt.Errorf("delegate DEL (network release): %w", err)
	}
	if err := removeState(state); err != nil {
		return fmt.Errorf("network released but CNI cache removal failed: %w", err)
	}
	return nil
}

func policyEndpoint(args *skel.CmdArgs) (endpoint.Endpoint, error) {
	ep, _, err := requestedPolicyEndpoint(args)
	return ep, err
}

func registerPolicyEndpoint(dir, record string, ep endpoint.Endpoint, address netip.Addr) error {
	ep.IP = address
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return endpoint.Register(ctx, dir, record, ep)
}
