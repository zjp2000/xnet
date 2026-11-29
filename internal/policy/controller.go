package policy

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"slices"
	"time"

	"github.com/containernetworking/plugins/pkg/ns"
	core "k8s.io/api/core/v1"
	networking "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	corelisters "k8s.io/client-go/listers/core/v1"
	netlisters "k8s.io/client-go/listers/networking/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"

	"github.com/zjp2000/xnet/internal/policy/endpoint"
	"github.com/zjp2000/xnet/internal/subnet"
)

type controller struct {
	dir, node, pool string
	cluster, local  netip.Prefix
	first, last     netip.Addr
	pods            corelisters.PodLister
	namespaces      corelisters.NamespaceLister
	policies        netlisters.NetworkPolicyLister
	host            string
	applied         map[string]string
}

// Start returns only after the API snapshot and initial kernel rules are ready.
// Rules survive agent exit; deleting them at restart would open traffic.
func Start(ctx context.Context, client kubernetes.Interface, node string, conf subnet.Config) (func(), error) {
	first, last, _, _, _, err := subnet.NetworkInfo(&conf)
	if err != nil {
		return nil, err
	}
	host, err := ns.GetCurrentNS()
	if err != nil {
		return nil, err
	}
	err = host.Do(func(ns.NetNS) error { return nil })
	_ = host.Close()
	if err != nil {
		return nil, fmt.Errorf("NetworkPolicy needs setns (CAP_SYS_ADMIN and a compatible seccomp profile): %w", err)
	}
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

	ctx, cancel := context.WithCancel(ctx)
	factory := informers.NewSharedInformerFactory(client, 0)
	stop := func() { cancel(); factory.Shutdown() }
	pods, namespaces, policies := factory.Core().V1().Pods(), factory.Core().V1().Namespaces(), factory.Networking().V1().NetworkPolicies()
	changes := make(chan struct{}, 1)
	notify := func() {
		select {
		case changes <- struct{}{}:
		default:
		}
	}
	var syncs []cache.InformerSynced
	for _, inf := range []cache.SharedIndexInformer{pods.Informer(), namespaces.Informer(), policies.Informer()} {
		h, err := inf.AddEventHandler(cache.ResourceEventHandlerFuncs{
			AddFunc: func(any) { notify() }, UpdateFunc: func(any, any) { notify() }, DeleteFunc: func(any) { notify() },
		})
		if err != nil {
			stop()
			return nil, err
		}
		syncs = append(syncs, h.HasSynced)
	}
	factory.Start(ctx.Done())
	startup, timeout := context.WithTimeout(ctx, 30*time.Second)
	defer timeout()
	if !cache.WaitForCacheSync(startup.Done(), syncs...) {
		stop()
		return nil, fmt.Errorf("sync NetworkPolicy API caches (check list/watch RBAC): %w", startup.Err())
	}
	cluster, err := netip.ParsePrefix(conf.PodCIDR)
	if err != nil {
		stop()
		return nil, err
	}
	local, err := netip.ParsePrefix(conf.NodeCIDR)
	if err != nil {
		stop()
		return nil, err
	}
	c := controller{dir: conf.PolicyDir, node: node, pool: first.String() + "-" + last.String(), cluster: cluster, local: local,
		first: netip.MustParseAddr(first.String()), last: netip.MustParseAddr(last.String()),
		pods: pods.Lister(), namespaces: namespaces.Lister(), policies: policies.Lister(), applied: make(map[string]string)}
	if err := c.reconcile(startup); err != nil {
		stop()
		return nil, err
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		// shortcut: poll the local CNI registry; switch to a file watch if attach latency or node density warrants it.
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for ctx.Err() == nil {
			select {
			case <-ctx.Done():
				return
			case <-changes:
			case <-ticker.C:
			}
			if err := c.reconcile(ctx); err != nil && ctx.Err() == nil {
				klog.ErrorS(err, "Reconcile NetworkPolicy; keeping last successful rules")
			}
		}
	}()
	return func() { stop(); <-done }, nil
}

func (c *controller) reconcile(ctx context.Context) error {
	records, err := endpoint.Read(c.dir)
	if err != nil {
		return err
	}
	namespaces, err := c.namespaces.List(labels.Everything())
	if err != nil {
		return err
	}
	policies, err := c.policies.List(labels.Everything())
	if err != nil {
		return err
	}
	pods, err := c.pods.List(labels.Everything())
	if err != nil {
		return err
	}
	s := snapshot{namespaces: make(map[string]labels.Set), policies: make(map[string][]*networking.NetworkPolicy)}
	for _, n := range namespaces {
		s.namespaces[n.Name] = n.Labels
	}
	for _, p := range policies {
		s.policies[p.Namespace] = append(s.policies[p.Namespace], p)
	}
	for _, pod := range pods {
		ip, err := netip.ParseAddr(pod.Status.PodIP)
		if err == nil && c.cluster.Contains(ip) && !c.local.Contains(ip) && pod.Spec.NodeName != c.node && pod.Spec.NodeName != "" &&
			safePod(pod) && pod.Status.Phase != core.PodSucceeded && pod.Status.Phase != core.PodFailed {
			s.pods = append(s.pods, podIP{pod, ip})
		}
	}
	matches := make(map[string]*core.Pod)
	counts := make(map[netip.Addr]int)
	live := make(map[string]ns.NetNS)
	for path, ep := range records {
		if ep.IP.Less(c.first) || c.last.Less(ep.IP) {
			return fmt.Errorf("endpoint %s/%s IP %s is outside this node's pool", ep.Namespace, ep.Name, ep.IP)
		}
		n, err := ep.OpenNS()
		if errors.Is(err, endpoint.ErrStaleNamespace) {
			continue
		}
		if err != nil {
			return err
		}
		defer n.Close()
		live[path] = n
		counts[ep.IP]++
		p, err := c.pods.Pods(ep.Namespace).Get(ep.Name)
		if err == nil && string(p.UID) == ep.UID && p.Spec.NodeName == c.node {
			matches[path] = p
		}
	}
	for path := range live {
		ep, pod := records[path], matches[path]
		_, nsKnown := s.namespaces[ep.Namespace]
		if safePod(pod) && nsKnown && counts[ep.IP] == 1 {
			s.pods = append(s.pods, podIP{pod, ep.IP})
		}
	}
	// Conflicting IP identities must never supply a selector-based allow rule.
	counts = make(map[netip.Addr]int)
	for _, p := range s.pods {
		counts[p.ip]++
	}
	s.pods = slices.DeleteFunc(s.pods, func(p podIP) bool { return counts[p.ip] != 1 })
	approved := make(map[netip.Addr]*core.Pod)
	for _, p := range s.pods {
		if p.pod.Spec.NodeName == c.node {
			approved[p.ip] = p.pod
		}
	}
	var attachments []attachment
	ready := make(map[string]string)
	applied := make(map[string]string)
	for path, n := range live {
		ep := records[path]
		acl := denyAll
		if pod := approved[ep.IP]; pod != nil {
			acl = s.rules(pod)
			attachments = append(attachments, attachment{ep.IP, acl})
			ready[path] = "ok:" + ep.Ticket
		} else if pod := matches[path]; pod != nil && !safePod(pod) {
			ready[path] = "reject:" + ep.Ticket + "\nNetworkPolicy requires all Pod containers to drop ALL capabilities and not be privileged"
		}
		script := podRules(c.pool, ep, acl)
		key := path + ":" + ep.Ticket
		if c.applied[key] != script {
			if err := n.Do(func(ns.NetNS) error { return applyRules(ctx, script) }); err != nil {
				return fmt.Errorf("apply NetworkPolicy in %s/%s: %w", ep.Namespace, ep.Name, err)
			}
		}
		applied[key] = script
	}
	slices.SortFunc(attachments, func(a, b attachment) int { return a.ip.Compare(b.ip) })
	script := hostRules(c.pool, attachments)
	if c.host != script {
		if err := applyRules(ctx, script); err != nil {
			return err
		}
		c.host = script
	}
	c.applied = applied
	for path, ack := range ready {
		previous, _ := os.ReadFile(path + ".ready")
		if string(previous) != ack {
			if err := os.WriteFile(path+".ready", []byte(ack), 0600); err != nil {
				return err
			}
		}
	}
	return nil
}
