package policy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"time"

	"github.com/containernetworking/plugins/pkg/ns"
	corelisters "k8s.io/client-go/listers/core/v1"
	networkinglisters "k8s.io/client-go/listers/networking/v1"

	"github.com/zjp2000/xnet/internal/policy/endpoint"
	"github.com/zjp2000/xnet/internal/subnet"
)

// shortcut: audit all tables serially; stagger the checks if node density makes a sweep too slow.
const policyAuditInterval = 30 * time.Second

type controller struct {
	dir, node, pool string
	cluster, local  netip.Prefix
	first, last     netip.Addr
	podLister       corelisters.PodLister
	namespaceLister corelisters.NamespaceLister
	policyLister    networkinglisters.NetworkPolicyLister
	host            appliedTable
	applied         map[string]appliedTable
	records         map[string]endpoint.Endpoint
	dirty           bool // desired state has not been fully applied
	nextAudit       time.Time
}

func newController(node string, conf subnet.Config) (*controller, error) {
	// 计算本节点实际可分配的 PodIP 范围
	first, last, _, err := subnet.NetworkInfo(&conf)
	if err != nil {
		return nil, err
	}
	// 探测 setns 是否可用, 能否进入 pod 的 netns
	host, err := ns.GetCurrentNS()
	if err != nil {
		return nil, err
	}
	err = host.Do(func(ns.NetNS) error { return nil })
	_ = host.Close()
	if err != nil {
		return nil, fmt.Errorf("NetworkPolicy needs setns (CAP_SYS_ADMIN and a compatible seccomp profile): %w", err)
	}

	// 准备 policyDir
	if err := os.MkdirAll(conf.PolicyDir, 0700); err != nil {
		return nil, err
	}
	fi, err := os.Lstat(conf.PolicyDir)
	if err != nil {
		return nil, err
	}
	if !fi.IsDir() || fi.Mode().Perm() != 0700 {
		return nil, fmt.Errorf("policy directory %s must be a private directory (0700)", conf.PolicyDir)
	}
	cluster, err := netip.ParsePrefix(conf.PodCIDR)
	if err != nil {
		return nil, err
	}
	local, err := netip.ParsePrefix(conf.NodeCIDR)
	if err != nil {
		return nil, err
	}
	return &controller{
		dir:     conf.PolicyDir,
		node:    node,
		pool:    first.String() + "-" + last.String(),
		cluster: cluster,
		local:   local,
		first:   netip.MustParseAddr(first.String()),
		last:    netip.MustParseAddr(last.String()),
		applied: make(map[string]appliedTable),
	}, nil
}

func (c *controller) reconcile(ctx context.Context, changed bool) error {
	c.dirty = c.dirty || changed
	records, err := c.readEndpointRecords()
	if err != nil {
		c.dirty = true
		return err
	}
	auditDue := !time.Now().Before(c.nextAudit)
	if !auditDue && !c.dirty && maps.Equal(c.records, records) {
		return nil
	}
	c.dirty = true

	// Validate opened handles before approving any local IP.
	netnsByPath := make(map[string]ns.NetNS, len(records))
	for path, ep := range records {
		netns, err := ep.OpenNS()
		if errors.Is(err, endpoint.ErrStaleNamespace) {
			delete(records, path)
			continue
		}
		if err != nil {
			return err
		}
		defer netns.Close()
		netnsByPath[path] = netns
	}

	s, err := c.buildSnapshot(records)
	if err != nil {
		return err
	}
	if err := c.apply(ctx, s, compile(s), records, netnsByPath, auditDue); err != nil {
		return err
	}
	c.records = records
	c.dirty = false
	if auditDue {
		c.nextAudit = time.Now().Add(policyAuditInterval)
	}
	return nil
}

func (c *controller) readEndpointRecords() (map[string]endpoint.Endpoint, error) {
	// 从 policyDir 读取 endpoint 信息保存到 records
	records, err := endpoint.Read(c.dir)
	if err != nil {
		return nil, err
	}
	// 检查每个 endpoint 是否有效
	for path, ep := range records {
		if ep.IP.Less(c.first) || c.last.Less(ep.IP) {
			return nil, fmt.Errorf("endpoint %s/%s IP %s is outside this node's pool", ep.Namespace, ep.Name, ep.IP)
		}
		// A netns can disappear even if CNI never removes the endpoint record.
		if err := ep.CheckNetNSIdentity(); errors.Is(err, endpoint.ErrStaleNamespace) {
			delete(records, path)
		} else if err != nil {
			return nil, err
		}
	}
	return records, nil
}

func (c *controller) apply(ctx context.Context, s *snapshot, compiled *compiledPolicy, records map[string]endpoint.Endpoint, netnsByPath map[string]ns.NetNS, audit bool) error {
	acks := make(map[string]string)
	// Discard removed registrations even when a subsequent table fails to sync.
	live := make(map[string]appliedTable, len(records))
	for path, ep := range records {
		key := path + ":" + ep.Ticket
		if state, ok := c.applied[key]; ok {
			live[key] = state
		}
	}
	c.applied = live
	for path, netns := range netnsByPath {
		ep := records[path]
		approved := s.pods[ep.IP].local
		if approved {
			if _, ok := compiled.podGroups(ep); !ok {
				return fmt.Errorf("missing NetworkPolicy binding for approved endpoint %s/%s (%s)", ep.Namespace, ep.Name, ep.IP)
			}
			acks[path] = "ok:" + ep.Ticket
		} else if s.rejected[path] {
			acks[path] = "reject:" + ep.Ticket + "\nNetworkPolicy requires all Pod containers to drop ALL capabilities and not be privileged"
		}
		key := path + ":" + ep.Ticket
		state := c.applied[key]
		// state.sync 同步 pod netns 中的 nft policy 到期望状态
		if err := state.sync(ctx, netns, compiled.podRules(c.pool, ep, approved), audit); err != nil {
			delete(c.applied, key)
			return fmt.Errorf("apply NetworkPolicy in %s/%s: %w", ep.Namespace, ep.Name, err)
		}
		// Keep successful Pod state even if a later table fails to sync.
		c.applied[key] = state
	}
	if err := c.host.sync(ctx, nil, compiled.hostRules(c.pool), audit); err != nil {
		return err
	}

	// CNI ADD can finish only after both Pod and host rules are installed.
	for path, ack := range acks {
		if err := acknowledge(path, records[path], ack); err != nil {
			return err
		}
	}
	return nil
}

func acknowledge(path string, ep endpoint.Endpoint, ack string) error {
	ackPath := path + ".ready"
	previous, _ := os.ReadFile(ackPath)
	if string(previous) == ack {
		return nil
	}
	current := func() (bool, error) {
		data, err := os.ReadFile(path + ".json")
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		var record endpoint.Endpoint
		if err := json.Unmarshal(data, &record); err != nil {
			return false, err
		}
		return record == ep, nil
	}
	// DEL removes the registration before the acknowledgement. Check both sides of
	// the write so a concurrent DEL cannot leave a stale acknowledgement behind.
	if ok, err := current(); !ok || err != nil {
		return err
	}
	if err := os.WriteFile(ackPath, []byte(ack), 0600); err != nil {
		return err
	}
	if ok, err := current(); !ok || err != nil {
		removeErr := os.Remove(ackPath)
		if errors.Is(removeErr, os.ErrNotExist) {
			removeErr = nil
		}
		return errors.Join(err, removeErr)
	}
	return nil
}
