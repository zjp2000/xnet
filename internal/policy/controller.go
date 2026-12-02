package policy

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"reflect"
	"slices"
	"sync/atomic"
	"time"

	"github.com/containernetworking/plugins/pkg/ns"
	core "k8s.io/api/core/v1"
	networking "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	"github.com/zjp2000/xnet/internal/policy/endpoint"
	"github.com/zjp2000/xnet/internal/subnet"
)

type policyController struct {
	client   client.Reader
	node     string
	onReady  func()
	fail     context.CancelCauseFunc
	config   atomic.Pointer[subnet.Config]
	revision atomic.Uint64
	rules    *ruleset
}

// SetupWithManager returns a one-shot activation callback for when the local datapath is ready.
// Rules survive agent exit; deleting them at restart would open traffic.
func SetupWithManager(mgr ctrl.Manager, node string, onReady func(), fail context.CancelCauseFunc) (func(subnet.Config), error) {
	c := &policyController{client: mgr.GetCache(), node: node, onReady: onReady, fail: fail}
	key := ctrl.Request{NamespacedName: client.ObjectKey{Name: node}}
	enqueueLocal := handler.EnqueueRequestsFromMapFunc(func(context.Context, client.Object) []ctrl.Request {
		return []ctrl.Request{key}
	})
	events := make(chan event.GenericEvent, 1)
	notify := func() {
		c.revision.Add(1)
		select {
		case events <- event.GenericEvent{Object: &core.Node{ObjectMeta: metav1.ObjectMeta{Name: node}}}:
		default: // A reconcile is already queued for the shared state.
		}
	}
	// Pod and Namespace controllers invalidate the shared membership index; only
	// the NetworkPolicy controller computes and commits the combined nft state.
	watchMembers := func(name string, obj client.Object, changed func(event.UpdateEvent) bool) error {
		return ctrl.NewControllerManagedBy(mgr).Named(name).
			WithOptions(controller.Options{CacheSyncTimeout: 30 * time.Second}).
			Watches(obj, enqueueLocal, builder.WithPredicates(predicate.Funcs{UpdateFunc: changed})).
			Complete(reconcile.Func(func(context.Context, ctrl.Request) (ctrl.Result, error) {
				notify()
				return ctrl.Result{}, nil
			}))
	}
	if err := watchMembers("xnet-policy-pod", &core.Pod{}, func(e event.UpdateEvent) bool {
		return podPolicyChanged(e.ObjectOld.(*core.Pod), e.ObjectNew.(*core.Pod))
	}); err != nil {
		return nil, err
	}
	if err := watchMembers("xnet-policy-namespace", &core.Namespace{}, func(e event.UpdateEvent) bool {
		return !maps.Equal(e.ObjectOld.GetLabels(), e.ObjectNew.GetLabels())
	}); err != nil {
		return nil, err
	}
	policyEvent := handler.EnqueueRequestsFromMapFunc(func(context.Context, client.Object) []ctrl.Request {
		c.revision.Add(1)
		return []ctrl.Request{key}
	})
	err := ctrl.NewControllerManagedBy(mgr).
		Named("xnet-networkpolicy").
		WithOptions(controller.Options{CacheSyncTimeout: 30 * time.Second}).
		Watches(&networking.NetworkPolicy{}, policyEvent, builder.WithPredicates(predicate.Funcs{
			UpdateFunc: func(e event.UpdateEvent) bool {
				return !reflect.DeepEqual(e.ObjectOld.(*networking.NetworkPolicy).Spec, e.ObjectNew.(*networking.NetworkPolicy).Spec)
			},
		})).
		WatchesRawSource(source.Channel(events, enqueueLocal)).
		Complete(c)
	if err != nil {
		return nil, err
	}
	return func(conf subnet.Config) {
		c.config.Store(&conf)
		notify()
	}, nil
}

func podPolicyChanged(old, next *core.Pod) bool {
	samePorts := func(a, b core.Container) bool {
		return slices.Equal(a.Ports, b.Ports) && restartableInit(a) == restartableInit(b)
	}
	return old.UID != next.UID || old.Spec.NodeName != next.Spec.NodeName ||
		old.Status.PodIP != next.Status.PodIP || terminalPod(old) != terminalPod(next) ||
		!maps.Equal(old.Labels, next.Labels) || safePod(old) != safePod(next) ||
		!slices.EqualFunc(old.Spec.Containers, next.Spec.Containers, samePorts) ||
		!slices.EqualFunc(old.Spec.InitContainers, next.Spec.InitContainers, samePorts)
}

func terminalPod(pod *core.Pod) bool {
	return pod.Status.Phase == core.PodSucceeded || pod.Status.Phase == core.PodFailed
}

func safePod(p *core.Pod) bool {
	if p == nil || p.Spec.HostNetwork || len(p.Spec.Containers) == 0 {
		return false
	}
	// AF_PACKET can bypass IP OUTPUT; workloads must not hold NET_RAW or NET_ADMIN.
	safe := func(ctx *core.SecurityContext) bool {
		if ctx == nil || ctx.Privileged != nil && *ctx.Privileged || ctx.Capabilities == nil {
			return false
		}
		return slices.Contains(ctx.Capabilities.Drop, "ALL") && !slices.ContainsFunc(ctx.Capabilities.Add, func(capability core.Capability) bool {
			return capability != "NET_BIND_SERVICE"
		})
	}
	for _, containers := range [][]core.Container{p.Spec.InitContainers, p.Spec.Containers} {
		for _, c := range containers {
			if !safe(c.SecurityContext) {
				return false
			}
		}
	}
	for _, c := range p.Spec.EphemeralContainers {
		if !safe(c.SecurityContext) {
			return false
		}
	}
	return true
}

func (c *policyController) Reconcile(ctx context.Context, _ ctrl.Request) (ctrl.Result, error) {
	conf := c.config.Load()
	if conf == nil || ctx.Err() != nil {
		return ctrl.Result{}, nil
	}

	// An event received during compilation must remain pending for the next reconcile.
	revision := c.revision.Load()
	if c.rules == nil {
		startup, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		rules, err := newRuleset(c.client, c.node, *conf)
		if err == nil {
			err = rules.reconcile(startup, revision)
		}
		if err != nil {
			if ctx.Err() == nil {
				c.fail(fmt.Errorf("initialize NetworkPolicy: %w", err))
			}
			return ctrl.Result{}, nil
		}
		c.rules = rules
		c.onReady()
	} else if err := c.rules.reconcile(ctx, revision); err != nil && ctx.Err() == nil {
		ctrl.LoggerFrom(ctx).Error(err, "Reconcile NetworkPolicy")
	}

	// shortcut: poll the local CNI registry; switch to a file watch if attach latency or node density warrants it.
	return ctrl.Result{RequeueAfter: time.Second}, nil
}

// shortcut: audit all tables serially; stagger the checks if node density makes a sweep too slow.
const policyAuditInterval = 30 * time.Second

type ruleset struct {
	dir, node, pool string
	cluster, local  netip.Prefix
	first, last     netip.Addr
	client          client.Reader
	index           policyIndex
	rejected        map[string]bool
	host            appliedTable
	applied         map[string]appliedTable
	records         map[string]endpoint.Endpoint
	revision        uint64
	nextAudit       time.Time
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
		client: reader, applied: make(map[string]appliedTable)}, nil
}

func (c *ruleset) reconcile(ctx context.Context, revision uint64) error {
	records, err := endpoint.Read(c.dir)
	if err != nil {
		return err
	}
	for path, ep := range records {
		if ep.IP.Less(c.first) || c.last.Less(ep.IP) {
			return fmt.Errorf("endpoint %s/%s IP %s is outside this node's pool", ep.Namespace, ep.Name, ep.IP)
		}
		// A netns can disappear even if CNI never removes the endpoint record.
		if err := ep.CheckNetNSIdentity(); errors.Is(err, endpoint.ErrStaleNamespace) {
			delete(records, path)
		} else if err != nil {
			return err
		}
	}
	changed := c.records == nil || c.revision != revision || !maps.Equal(c.records, records)
	audit := !time.Now().Before(c.nextAudit)
	if !changed && !audit {
		return nil
	}
	// Do not skip a retry after a partial apply, even if the records revert.
	c.records = nil
	live := make(map[string]ns.NetNS, len(records))
	for path, ep := range records {
		n, err := ep.OpenNS()
		if errors.Is(err, endpoint.ErrStaleNamespace) {
			delete(records, path)
			changed = true
			continue
		}
		if err != nil {
			return err
		}
		defer n.Close()
		live[path] = n
	}
	if changed {
		input, err := c.readPolicyInput(ctx, records)
		if err != nil {
			return err
		}
		c.index.update(input.policies, input.pods, input.namespaces)
		c.rejected = input.rejected
	}
	if err := c.apply(ctx, records, live, audit); err != nil {
		return err
	}
	c.records, c.revision = records, revision
	if audit {
		c.nextAudit = time.Now().Add(policyAuditInterval)
	}
	return nil
}

type policyInput struct {
	policies   []*networking.NetworkPolicy
	namespaces map[string]labels.Set
	pods       map[netip.Addr]podIP
	rejected   map[string]bool // local records whose Pod violates the capability requirements
}

func (c *ruleset) readPolicyInput(ctx context.Context, records map[string]endpoint.Endpoint) (policyInput, error) {
	// The compiler only reads informer objects, including their labels and specs.
	var namespaces core.NamespaceList
	if err := c.client.List(ctx, &namespaces, client.UnsafeDisableDeepCopy); err != nil {
		return policyInput{}, err
	}
	var policies networking.NetworkPolicyList
	if err := c.client.List(ctx, &policies, client.UnsafeDisableDeepCopy); err != nil {
		return policyInput{}, err
	}
	var pods core.PodList
	if err := c.client.List(ctx, &pods, client.UnsafeDisableDeepCopy); err != nil {
		return policyInput{}, err
	}
	nsLabels := make(map[string]labels.Set, len(namespaces.Items))
	for _, n := range namespaces.Items {
		nsLabels[n.Name] = n.Labels
	}
	var policyList []*networking.NetworkPolicy
	for i := range policies.Items {
		policyList = append(policyList, &policies.Items[i])
	}
	eligible := make(map[netip.Addr]podIP)
	addPod := func(ip netip.Addr, pod *core.Pod, local bool) {
		// Conflicting IP identities must never supply a selector-based allow rule.
		if _, conflict := eligible[ip]; conflict {
			eligible[ip] = podIP{}
			return
		}
		eligible[ip] = podIP{pod: pod, ip: ip, local: local}
	}
	localPods := make(map[client.ObjectKey]*core.Pod)
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.Spec.NodeName == c.node {
			localPods[client.ObjectKeyFromObject(pod)] = pod
			continue
		}
		ip, err := netip.ParseAddr(pod.Status.PodIP)
		if err == nil && c.cluster.Contains(ip) && !c.local.Contains(ip) && pod.Spec.NodeName != "" &&
			safePod(pod) && !terminalPod(pod) {
			addPod(ip, pod, false)
		}
	}
	// Only live CNI records can establish local Pod identity.
	counts := make(map[netip.Addr]int)
	for _, ep := range records {
		counts[ep.IP]++
	}
	rejected := make(map[string]bool)
	for path, ep := range records {
		pod := localPods[client.ObjectKey{Namespace: ep.Namespace, Name: ep.Name}]
		if pod == nil || string(pod.UID) != ep.UID {
			continue
		}
		if !safePod(pod) {
			rejected[path] = true
		} else if _, nsKnown := nsLabels[ep.Namespace]; nsKnown && counts[ep.IP] == 1 {
			addPod(ep.IP, pod, true)
		}
	}
	maps.DeleteFunc(eligible, func(_ netip.Addr, p podIP) bool { return p.pod == nil })
	return policyInput{policies: policyList, pods: eligible, namespaces: nsLabels, rejected: rejected}, nil
}

func (c *ruleset) apply(ctx context.Context, records map[string]endpoint.Endpoint, live map[string]ns.NetNS, audit bool) error {
	ready := make(map[string]string)
	applied := make(map[string]appliedTable, len(live))
	for path, n := range live {
		ep := records[path]
		approved := c.index.pods[ep.IP].local
		if approved {
			ready[path] = "ok:" + ep.Ticket
		} else if c.rejected[path] {
			ready[path] = "reject:" + ep.Ticket + "\nNetworkPolicy requires all Pod containers to drop ALL capabilities and not be privileged"
		}
		key := path + ":" + ep.Ticket
		state := c.applied[key]
		if err := state.sync(ctx, n, c.index.podRules(c.pool, ep, approved), audit); err != nil {
			delete(c.applied, key)
			return fmt.Errorf("apply NetworkPolicy in %s/%s: %w", ep.Namespace, ep.Name, err)
		}
		c.applied[key] = state
		applied[key] = state
	}
	if err := c.host.sync(ctx, nil, c.index.hostRules(c.pool), audit); err != nil {
		return err
	}
	c.applied = applied
	// CNI ADD can finish only after both Pod and host rules are installed.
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
