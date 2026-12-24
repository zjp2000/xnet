package policy

import (
	"context"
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
	needsSync := c.dirty || changed
	c.dirty = true
	records, err := c.readEndpointRecords()
	if err != nil {
		return err
	}
	auditDue := !time.Now().Before(c.nextAudit)
	if !needsSync && !auditDue && maps.Equal(c.records, records) {
		c.dirty = false
		return nil
	}

	active, err := openEndpoints(records, endpoint.Endpoint.OpenNS)
	if err != nil {
		return err
	}
	defer closeEndpoints(active)

	s, err := c.buildSnapshot(records)
	if err != nil {
		return err
	}
	if err := c.apply(ctx, s, compile(s), active, auditDue); err != nil {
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

type activeEndpoint struct {
	path   string
	record endpoint.Endpoint
	netns  ns.NetNS
}

func (ep activeEndpoint) cacheKey() string {
	return ep.path + ":" + ep.record.Ticket
}

// Filter records in place so the snapshot and the applied handles use the same registrations.
func openEndpoints(records map[string]endpoint.Endpoint, open func(endpoint.Endpoint) (ns.NetNS, error)) ([]activeEndpoint, error) {
	active := make([]activeEndpoint, 0, len(records))
	for path, record := range records {
		netns, err := open(record)
		if errors.Is(err, endpoint.ErrStaleNamespace) {
			delete(records, path)
			continue
		}
		if err != nil {
			closeEndpoints(active)
			return nil, err
		}
		active = append(active, activeEndpoint{path, record, netns})
	}
	return active, nil
}

func closeEndpoints(active []activeEndpoint) {
	for _, ep := range active {
		_ = ep.netns.Close()
	}
}

func endpointDecision(ep activeEndpoint, s *snapshot, compiled *compiledPolicy) (*podBinding, string, error) {
	record := ep.record
	if s.pods[record.IP].local {
		if bound, ok := compiled.bindings[record.IP]; ok {
			return &bound, "ok:" + record.Ticket, nil
		}
		return nil, "", fmt.Errorf("missing NetworkPolicy binding for approved endpoint %s/%s (%s)", record.Namespace, record.Name, record.IP)
	}
	if s.rejected[ep.path] {
		return nil, "reject:" + record.Ticket + "\nNetworkPolicy requires all Pod containers to drop ALL capabilities and not be privileged", nil
	}
	return nil, "", nil
}

func acknowledgeEndpoints(active []activeEndpoint, acks []string) error {
	for i, ep := range active {
		if acks[i] == "" {
			continue
		}
		if err := endpoint.Acknowledge(ep.path, ep.record, acks[i]); err != nil {
			return err
		}
	}
	return nil
}

func (c *controller) apply(ctx context.Context, s *snapshot, compiled *compiledPolicy, active []activeEndpoint, audit bool) error {
	// Discard removed registrations even when a subsequent table fails to sync.
	live := make(map[string]appliedTable, len(active))
	for _, ep := range active {
		key := ep.cacheKey()
		if state, ok := c.applied[key]; ok {
			live[key] = state
		}
	}
	c.applied = live

	acks := make([]string, len(active))
	var missingBinding error
	for i, ep := range active {
		binding, ack, err := endpointDecision(ep, s, compiled)
		if err != nil {
			missingBinding = err
		}
		acks[i] = ack
		key := ep.cacheKey()
		state := c.applied[key]
		if err := state.sync(ctx, ep.netns, compiled.podRules(c.pool, ep.record, binding), audit); err != nil {
			delete(c.applied, key)
			return errors.Join(missingBinding, fmt.Errorf("apply NetworkPolicy in %s/%s: %w", ep.record.Namespace, ep.record.Name, err))
		}
		// Keep successful Pod state even if a later table fails to sync.
		c.applied[key] = state
	}
	if err := c.host.sync(ctx, nil, compiled.hostRules(c.pool), audit); err != nil {
		return errors.Join(missingBinding, err)
	}
	if missingBinding != nil {
		// Both tables now isolate the unbound IP; retry without confirming any registration.
		return missingBinding
	}
	// CNI ADD can finish only after both Pod and host rules are installed.
	return acknowledgeEndpoints(active, acks)
}
