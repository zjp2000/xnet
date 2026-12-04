// Modified for XNet.

package main

import (
	"context"
	"encoding/json"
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

	delete(n.Delegate, "xnetPolicyDir")
	delete(n.Delegate, "xnetPolicyRecord")
	var ep endpoint.Endpoint
	var record string
	if conf.PolicyDir != "" {
		ep, err = policyEndpoint(args)
		if err != nil {
			return err
		}
		record = endpoint.RecordName(args.ContainerID, ep)
		n.Delegate["xnetPolicyDir"] = conf.PolicyDir
		n.Delegate["xnetPolicyRecord"] = record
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

	if conf.IPvlanL3() {
		// 委托 ADD 已成功，后续配置失败时回收接口和 IPAM；DEL 失败则保留缓存供重试。
		defer func() {
			if err != nil {
				if conf.PolicyDir != "" {
					if forgetErr := endpoint.Forget(conf.PolicyDir, args.ContainerID, record); forgetErr != nil {
						err = errors.Join(err, forgetErr)
						return
					}
				}
				delErr := invoke.DelegateDel(context.TODO(), n.Delegate["type"].(string), buf, nil)
				if delErr == nil {
					delErr = os.Remove(path)
				}
				err = errors.Join(err, delErr)
			}
		}()
		result, err = configureIPvlanL3(args, result)
		if err != nil {
			return err
		}
		if conf.PolicyDir != "" {
			if err := registerPolicyEndpoint(conf.PolicyDir, args.ContainerID, ep, result); err != nil {
				return err
			}
		}
	} else {
		// shortcut: 邻居表写入失败不影响 ADD 返回成功；完善回滚后再向运行时报告错误。
		updateNeigh(neighs, args)
	}
	return types.PrintResult(result, n.CNIVersion)
}

func cmdDel(args *skel.CmdArgs) (err error) {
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

	defer func() {
		cleanup(err)
	}()

	var ncToDel struct {
		types.NetConf
		PolicyDir    string `json:"xnetPolicyDir"`
		PolicyRecord string `json:"xnetPolicyRecord"`
	}
	if err = json.Unmarshal(netConfBytes, &ncToDel); err != nil {
		return fmt.Errorf("failed to parse netconf: %v", err)
	}
	if ncToDel.PolicyDir != "" {
		if err := endpoint.Forget(ncToDel.PolicyDir, args.ContainerID, ncToDel.PolicyRecord); err != nil {
			return err
		}
	}
	return invoke.DelegateDel(context.TODO(), ncToDel.Type, netConfBytes, nil)
}

func policyEndpoint(args *skel.CmdArgs) (endpoint.Endpoint, error) {
	meta := struct {
		types.CommonArgs
		K8S_POD_NAMESPACE types.UnmarshallableString
		K8S_POD_NAME      types.UnmarshallableString
		K8S_POD_UID       types.UnmarshallableString
	}{CommonArgs: types.CommonArgs{IgnoreUnknown: true}}
	if err := types.LoadArgs(args.Args, &meta); err != nil {
		return endpoint.Endpoint{}, fmt.Errorf("read Kubernetes CNI args: %w", err)
	}
	return endpoint.Endpoint{
		Namespace: string(meta.K8S_POD_NAMESPACE), Name: string(meta.K8S_POD_NAME), UID: string(meta.K8S_POD_UID),
		NetNS: args.Netns, IfName: args.IfName,
	}, nil
}

func registerPolicyEndpoint(dir, containerID string, ep endpoint.Endpoint, result types.Result) error {
	res, err := current.NewResultFromResult(result)
	if err != nil {
		return err
	}
	if len(res.IPs) != 1 || res.IPs[0].Address.IP.To4() == nil {
		return fmt.Errorf("NetworkPolicy requires exactly one IPv4 address")
	}
	ep.IP, _ = netip.AddrFromSlice(res.IPs[0].Address.IP.To4())
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return endpoint.Register(ctx, dir, containerID, ep)
}

func cmdCheck(args *skel.CmdArgs) error {
	// shortcut: CHECK 目前不检查网络状态；生产使用前需实现对委托插件状态的校验。
	return nil
}
