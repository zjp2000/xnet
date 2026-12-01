package policy

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"slices"
	"sync/atomic"
	"time"

	"github.com/containernetworking/plugins/pkg/ns"
	core "k8s.io/api/core/v1"
	networking "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/source"

	"github.com/zjp2000/xnet/internal/policy/endpoint"
	"github.com/zjp2000/xnet/internal/subnet"
)

type policyController struct {
	client  client.Reader
	node    string
	onReady func()
	fail    context.CancelCauseFunc
	config  atomic.Pointer[subnet.Config]
	rules   *ruleset
}

// SetupWithManager returns a one-shot activation callback for when the local datapath is ready.
// Rules survive agent exit; deleting them at restart would open traffic.
func SetupWithManager(mgr ctrl.Manager, node string, onReady func(), fail context.CancelCauseFunc) (func(subnet.Config), error) {
	c := &policyController{client: mgr.GetCache(), node: node, onReady: onReady, fail: fail}
	key := ctrl.Request{NamespacedName: client.ObjectKey{Name: node}}
	enqueueLocal := handler.EnqueueRequestsFromMapFunc(func(context.Context, client.Object) []ctrl.Request {
		return []ctrl.Request{key}
	})
	start := make(chan event.GenericEvent, 1)
	err := ctrl.NewControllerManagedBy(mgr).
		Named("xnet-networkpolicy").
		WithOptions(controller.Options{CacheSyncTimeout: 30 * time.Second}).
		Watches(&core.Pod{}, enqueueLocal).
		Watches(&core.Namespace{}, enqueueLocal).
		Watches(&networking.NetworkPolicy{}, enqueueLocal).
		WatchesRawSource(source.Channel(start, enqueueLocal)).
		Complete(c)
	if err != nil {
		return nil, err
	}
	return func(conf subnet.Config) {
		c.config.Store(&conf)
		start <- event.GenericEvent{Object: &core.Node{ObjectMeta: metav1.ObjectMeta{Name: node}}}
	}, nil
}

func (c *policyController) Reconcile(ctx context.Context, _ ctrl.Request) (ctrl.Result, error) {
	// nodeController 会将 config 写入
	conf := c.config.Load()
	if conf == nil || ctx.Err() != nil {
		return ctrl.Result{}, nil
	}

	if c.rules == nil {
		startup, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		rules, err := newRuleset(c.client, c.node, *conf)
		if err == nil {
			err = rules.reconcile(startup)
		}
		if err != nil {
			if ctx.Err() == nil {
				c.fail(fmt.Errorf("initialize NetworkPolicy: %w", err))
			}
			return ctrl.Result{}, nil
		}
		c.rules = rules
		c.onReady()
	} else if err := c.rules.reconcile(ctx); err != nil && ctx.Err() == nil {
		ctrl.LoggerFrom(ctx).Error(err, "Reconcile NetworkPolicy")
	}

	// shortcut: poll the local CNI registry; switch to a file watch if attach latency or node density warrants it.
	return ctrl.Result{RequeueAfter: time.Second}, nil
}

type ruleset struct {
	dir, node, pool string
	cluster, local  netip.Prefix
	first, last     netip.Addr
	client          client.Reader
	host            string
	applied         map[string]string
}

func newRuleset(reader client.Reader, node string, conf subnet.Config) (*ruleset, error) {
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
	cluster, err := netip.ParsePrefix(conf.PodCIDR)
	if err != nil {
		return nil, err
	}
	local, err := netip.ParsePrefix(conf.NodeCIDR)
	if err != nil {
		return nil, err
	}
	return &ruleset{dir: conf.PolicyDir, node: node, pool: first.String() + "-" + last.String(), cluster: cluster, local: local,
		first: netip.MustParseAddr(first.String()), last: netip.MustParseAddr(last.String()),
		client: reader, applied: make(map[string]string)}, nil
}

func (c *ruleset) reconcile(ctx context.Context) error {
	records, err := endpoint.Read(c.dir)
	if err != nil {
		return err
	}
	// Rule generation only reads these objects, including their labels and specs.
	var namespaces core.NamespaceList
	if err := c.client.List(ctx, &namespaces, client.UnsafeDisableDeepCopy); err != nil {
		return err
	}
	var policies networking.NetworkPolicyList
	if err := c.client.List(ctx, &policies, client.UnsafeDisableDeepCopy); err != nil {
		return err
	}
	var pods core.PodList
	if err := c.client.List(ctx, &pods, client.UnsafeDisableDeepCopy); err != nil {
		return err
	}
	s := snapshot{namespaces: make(map[string]labels.Set), policies: make(map[string][]*networking.NetworkPolicy)}
	for _, n := range namespaces.Items {
		s.namespaces[n.Name] = n.Labels
	}
	for i := range policies.Items {
		p := &policies.Items[i]
		s.policies[p.Namespace] = append(s.policies[p.Namespace], p)
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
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
		var pod core.Pod
		if err := c.client.Get(ctx, client.ObjectKey{Namespace: ep.Namespace, Name: ep.Name}, &pod, client.UnsafeDisableDeepCopy); err == nil &&
			string(pod.UID) == ep.UID && pod.Spec.NodeName == c.node {
			matches[path] = &pod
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
