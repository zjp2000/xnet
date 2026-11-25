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
	// 运行时从标准输入提供 CNI 配置；节点网段和父接口由 xnetd 另行发布。
	n, err := loadNetConf(args.StdinData)
	if err != nil {
		return err
	}

	conf, err := subnet.ReadConf(n.SubnetFile)
	if err != nil {
		return err
	}

	neighs, err := genDelegateInfo(n, conf)
	if err != nil {
		return fmt.Errorf("failed to generate delegate info: %w", err)
	}

	// 先写缓存再创建网络，避免在缓存写入失败后留下无法按原配置清理的资源。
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

	// shortcut: 邻居表写入失败不影响 ADD 返回成功；完善回滚后再向运行时报告错误。
	updateNeigh(neighs, args)
	return types.PrintResult(result, n.CNIVersion)
}

func cmdDel(args *skel.CmdArgs) error {
	n, err := loadNetConf(args.StdinData)
	if err != nil {
		return err
	}

	// 使用 ADD 时的委托配置，不依赖可能已变更或被撤下的节点子网文件。
	cleanup, netConfBytes, err := consumeContNetConf(args.ContainerID, n.DataDir)
	if err != nil {
		if os.IsNotExist(err) {
			// 缓存已不存在时，允许重复调用 DEL。
			return nil
		}
		return err
	}

	// shortcut: 这里的 err 不包含 DelegateDel 的返回值；完善 DEL 重试时，应在委托失败后保留缓存。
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
	// shortcut: CHECK 目前不检查网络状态；生产使用前需实现对委托插件状态的校验。
	return nil
}
