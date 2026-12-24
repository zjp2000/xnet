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
	if err := validateAddResult(result); err != nil {
		return fmt.Errorf("validate delegate ADD result: %w", err)
	}
	if err := configurePodDefaultRoute(args, result); err != nil {
		return err
	}
	if state.policyDir != "" {
		if err := registerPolicyEndpoint(state.policyDir, state.policyRecord, ep, result); err != nil {
			return fmt.Errorf("register policy endpoint: %w", err)
		}
	}
	if err := types.PrintResult(result, n.CNIVersion); err != nil {
		return fmt.Errorf("print CNI ADD result: %w", err)
	}
	return nil
}

func validateAddResult(result *current.Result) error {
	if result == nil || len(result.IPs) == 0 {
		return errors.New("delegate returned no IP configuration")
	}
	for i, ipc := range result.IPs {
		if ipc == nil || ipc.Address.IP.To4() == nil {
			return fmt.Errorf("delegate returned invalid IPv4 configuration at index %d", i)
		}
		if ones, bits := ipc.Address.Mask.Size(); bits != 32 || ones < 0 {
			return fmt.Errorf("delegate returned invalid IPv4 prefix at index %d", i)
		}
	}
	return nil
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

func registerPolicyEndpoint(dir, record string, ep endpoint.Endpoint, result *current.Result) error {
	if result == nil || len(result.IPs) != 1 || result.IPs[0] == nil || result.IPs[0].Address.IP.To4() == nil {
		return errors.New("NetworkPolicy requires exactly one IPv4 address")
	}
	ep.IP, _ = netip.AddrFromSlice(result.IPs[0].Address.IP.To4())
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return endpoint.Register(ctx, dir, record, ep)
}
