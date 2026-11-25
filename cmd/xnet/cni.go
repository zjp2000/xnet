// Modified for XNet.

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"

	"github.com/containernetworking/cni/pkg/invoke"
	"github.com/containernetworking/cni/pkg/skel"
	"github.com/containernetworking/cni/pkg/types"

	"github.com/zjp2000/xnet/internal/subnet"
)

func cmdAdd(args *skel.CmdArgs) error {
	// 配置数据来自标准输入
	n, err := loadNetConf(args.StdinData)
	if err != nil {
		return err
	}
	//fmt.Printf("Netconf info: %+v\n", n)

	conf, err := subnet.ReadConf(n.SubnetFile)
	if err != nil {
		return err
	}

	neighs, err := genDelegateInfo(n, conf)
	if err != nil {
		return fmt.Errorf("failed to generate delegate info: %w", err)
	}

	//fmt.Printf("n.Delegate = %+v\n", n.Delegate)
	//return fmt.Errorf("return")

	buf, _ := json.Marshal(n.Delegate)
	path, err := saveContNetConf(args.ContainerID, n.DataDir, buf)
	if err != nil {
		return err
	}

	result, err := invoke.DelegateAdd(context.TODO(), n.Delegate["type"].(string), buf, nil)
	if err != nil {
		_ = os.Remove(path)
		return err
	}

	// 更新neigh参数
	updateNeigh(neighs, args)
	return types.PrintResult(result, n.CNIVersion)
}

func cmdDel(args *skel.CmdArgs) error {
	// 配置数据来自标准输入
	n, err := loadNetConf(args.StdinData)
	if err != nil {
		return err
	}

	cleanup, netConfBytes, err := consumeContNetConf(args.ContainerID, n.DataDir)
	if err != nil {
		if os.IsNotExist(err) {
			// Per spec should ignore error if resources are missing / already removed
			return nil
		}
		return err
	}

	// cleanup will work when no error happens
	defer func() {
		cleanup(err)
	}()

	ncToDel := &types.NetConf{}
	if err = json.Unmarshal(netConfBytes, ncToDel); err != nil {
		return fmt.Errorf("failed to parse netconf: %v", err)
	}

	return invoke.DelegateDel(context.TODO(), ncToDel.Type, netConfBytes, nil)
}

func cmdCheck(args *skel.CmdArgs) error {
	// shortcut: CHECK is a no-op; verify delegate state before production use.
	return nil
}
