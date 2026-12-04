package policy

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/containernetworking/plugins/pkg/ns"
	core "k8s.io/api/core/v1"
	networking "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/labels"

	"github.com/zjp2000/xnet/internal/policy/endpoint"
	"github.com/zjp2000/xnet/internal/subnet"
)

// shortcut: audit all tables serially; stagger the checks if node density makes a sweep too slow.
const policyAuditInterval = 30 * time.Second

type ruleset struct {
	dir, node, pool string
	cluster, local  netip.Prefix
	first, last     netip.Addr
	pods            map[string]*core.Pod
	remote          map[netip.Addr]map[string]*core.Pod
	policies        map[string]map[string]*networking.NetworkPolicy
	index           policyIndex
	rejected        map[string]bool
	host            appliedTable
	applied         map[string]appliedTable
	records         map[string]endpoint.Endpoint
	dirty           bool // desired state has not been fully applied
	nextAudit       time.Time
}

func newRuleset(node string, conf subnet.Config) (*ruleset, error) {
	// 计算本节点实际可分配的 PodIP 范围
	first, last, _, _, _, err := subnet.NetworkInfo(&conf)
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
	return &ruleset{
		dir:      conf.PolicyDir,
		node:     node,
		pool:     first.String() + "-" + last.String(),
		cluster:  cluster,
		local:    local,
		first:    netip.MustParseAddr(first.String()),
		last:     netip.MustParseAddr(last.String()),
		pods:     make(map[string]*core.Pod),
		remote:   make(map[netip.Addr]map[string]*core.Pod),
		policies: make(map[string]map[string]*networking.NetworkPolicy),
		rejected: make(map[string]bool),
		applied:  make(map[string]appliedTable),
	}, nil
}

func (c *ruleset) reconcile(ctx context.Context, pending *pendingChanges) error {
	records, err := c.readEndpointRecords()
	if err != nil {
		return err
	}
	auditDue := !time.Now().Before(c.nextAudit)
	if !auditDue && !c.dirty && maps.Equal(c.records, records) && pending.empty() {
		return nil
	}

	// Validate the handles before consuming events or approving any local IP.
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

	if changes := pending.take(); len(changes) != 0 || !maps.Equal(c.records, records) {
		c.updateInput(changes, records)
	}
	c.records, c.dirty = records, true
	if err := c.apply(ctx, records, netnsByPath, auditDue); err != nil {
		return err
	}
	c.dirty = false
	if auditDue {
		c.nextAudit = time.Now().Add(policyAuditInterval)
	}
	return nil
}

func (c *ruleset) readEndpointRecords() (map[string]endpoint.Endpoint, error) {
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

func (c *ruleset) updateInput(changes map[eventKey]any, records map[string]endpoint.Endpoint) {
	pods := make(map[netip.Addr]podIP) // affected IPs; a zero value removes the IP
	namespaces := make(map[string]labels.Set)
	policies := make(map[string][]*networking.NetworkPolicy)
	for event, obj := range changes {
		switch event.kind {
		case podEvent:
			if ip := c.remoteIP(c.pods[event.key]); ip.IsValid() {
				delete(c.remote[ip], event.key)
				if len(c.remote[ip]) == 0 {
					delete(c.remote, ip)
				}
				pods[ip] = podIP{}
			}
			if obj == nil {
				delete(c.pods, event.key)
				continue
			}
			pod := obj.(*core.Pod)
			c.pods[event.key] = pod
			if ip := c.remoteIP(pod); ip.IsValid() {
				if c.remote[ip] == nil {
					c.remote[ip] = make(map[string]*core.Pod)
				}
				c.remote[ip][event.key] = pod
				pods[ip] = podIP{}
			}
		case namespaceEvent:
			namespaces[event.key] = nil // deleted; a present namespace may have no labels
			if obj != nil {
				namespaces[event.key] = labels.Set(obj.(*core.Namespace).Labels)
				if namespaces[event.key] == nil {
					namespaces[event.key] = labels.Set{}
				}
			}
		case policyEvent:
			namespace, name, _ := strings.Cut(event.key, "/")
			if obj == nil {
				delete(c.policies[namespace], name)
				if len(c.policies[namespace]) == 0 {
					delete(c.policies, namespace)
				}
			} else {
				if c.policies[namespace] == nil {
					c.policies[namespace] = make(map[string]*networking.NetworkPolicy)
				}
				c.policies[namespace][name] = obj.(*networking.NetworkPolicy)
			}
			policies[namespace] = nil
		}
	}
	for ip := range pods {
		// Conflicting identities must not supply a selector-based allow rule.
		if candidates := c.remote[ip]; len(candidates) == 1 {
			for _, pod := range candidates {
				pods[ip] = podIP{pod: pod, ip: ip}
			}
		}
	}
	for namespace := range policies {
		policies[namespace] = slices.Collect(maps.Values(c.policies[namespace]))
	}

	counts := make(map[netip.Addr]int)
	for path, ep := range c.records {
		if records[path] != ep {
			pods[ep.IP] = podIP{}
			delete(c.rejected, path)
		}
	}
	for path, ep := range records {
		counts[ep.IP]++
		_, podChanged := changes[eventKey{podEvent, ep.Namespace + "/" + ep.Name}]
		_, nsChanged := namespaces[ep.Namespace]
		if ep != c.records[path] || podChanged || nsChanged {
			pods[ep.IP] = podIP{}
		}
	}
	for path, ep := range records {
		if _, affected := pods[ep.IP]; !affected {
			continue
		}
		delete(c.rejected, path)
		pod := c.pods[ep.Namespace+"/"+ep.Name]
		if pod == nil || pod.Spec.NodeName != c.node || string(pod.UID) != ep.UID {
			continue
		}
		if !safePod(pod) {
			c.rejected[path] = true
			continue
		}
		nsLabels, changed := namespaces[ep.Namespace]
		if !changed {
			nsLabels = c.index.namespaces[ep.Namespace]
		}
		if nsLabels != nil && counts[ep.IP] == 1 {
			pods[ep.IP] = podIP{pod: pod, ip: ep.IP, local: true}
		}
	}
	c.index.update(pods, namespaces, policies)
}

func (c *ruleset) remoteIP(pod *core.Pod) netip.Addr {
	if pod != nil && pod.Spec.NodeName != c.node && pod.Spec.NodeName != "" && !terminalPod(pod) {
		ip, err := netip.ParseAddr(pod.Status.PodIP)
		if err == nil && c.cluster.Contains(ip) && !c.local.Contains(ip) && safePod(pod) {
			return ip
		}
	}
	return netip.Addr{}
}

func (c *ruleset) apply(ctx context.Context, records map[string]endpoint.Endpoint, netnsByPath map[string]ns.NetNS, audit bool) error {
	acks := make(map[string]string)
	nextApplied := make(map[string]appliedTable, len(netnsByPath))
	for path, netns := range netnsByPath {
		ep := records[path]
		approved := c.index.pods[ep.IP].local
		if approved {
			acks[path] = "ok:" + ep.Ticket
		} else if c.rejected[path] {
			acks[path] = "reject:" + ep.Ticket + "\nNetworkPolicy requires all Pod containers to drop ALL capabilities and not be privileged"
		}
		key := path + ":" + ep.Ticket
		state := c.applied[key]
		// state.sync 同步 pod netns 中的 nft policy 到期望状态
		if err := state.sync(ctx, netns, c.index.podRules(c.pool, ep, approved), audit); err != nil {
			delete(c.applied, key)
			return fmt.Errorf("apply NetworkPolicy in %s/%s: %w", ep.Namespace, ep.Name, err)
		}
		// Keep successful Pod state even if a later table fails to sync.
		c.applied[key] = state
		nextApplied[key] = state
	}
	if err := c.host.sync(ctx, nil, c.index.hostRules(c.pool), audit); err != nil {
		return err
	}
	c.applied = nextApplied

	// CNI ADD can finish only after both Pod and host rules are installed.
	for path, ack := range acks {
		ackPath := path + ".ready"
		previous, _ := os.ReadFile(ackPath)
		if string(previous) == ack {
			continue
		}
		if err := os.WriteFile(ackPath, []byte(ack), 0600); err != nil {
			return err
		}
	}
	return nil
}
