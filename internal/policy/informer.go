package policy

import (
	"context"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sync"
	"time"

	core "k8s.io/api/core/v1"
	networking "k8s.io/api/networking/v1"
	coreinformers "k8s.io/client-go/informers/core/v1"
	networkinginformers "k8s.io/client-go/informers/networking/v1"
	"k8s.io/client-go/kubernetes"
	corelisters "k8s.io/client-go/listers/core/v1"
	networkinglisters "k8s.io/client-go/listers/networking/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"

	"github.com/zjp2000/xnet/internal/subnet"
)

func watchChanges[T any](informer cache.SharedIndexInformer, wake chan<- struct{}, changed func(*T, *T) bool) (cache.ResourceEventHandlerRegistration, error) {
	trigger := func() {
		select {
		case wake <- struct{}{}:
		default:
		}
	}
	return informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(_ any) { trigger() },
		UpdateFunc: func(old, next any) {
			if changed(old.(*T), next.(*T)) {
				trigger()
			}
		},
		DeleteFunc: func(_ any) { trigger() },
	})
}

// Run waits for the local datapath and all three informer handlers before installing policy.
// Rules survive exit; deleting them at restart would open traffic.
func Run(ctx context.Context, kube kubernetes.Interface, node string, activate <-chan subnet.Config, onReady func()) error {
	pods := coreinformers.NewPodInformer(kube, "", 0, nil)
	namespaces := coreinformers.NewNamespaceInformer(kube, 0, nil)
	policies := networkinginformers.NewNetworkPolicyInformer(kube, "", 0, nil)
	wake := make(chan struct{}, 1)
	podHandler, err := watchChanges(pods, wake, podPolicyChanged)
	if err != nil {
		return err
	}
	nsHandler, err := watchChanges(namespaces, wake, func(old, next *core.Namespace) bool {
		return !maps.Equal(old.Labels, next.Labels)
	})
	if err != nil {
		return err
	}
	policyHandler, err := watchChanges(policies, wake, func(old, next *networking.NetworkPolicy) bool {
		return !reflect.DeepEqual(old.Spec, next.Spec)
	})
	if err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer func() {
		cancel()
		wg.Wait()
	}()
	for _, informer := range []cache.SharedIndexInformer{pods, namespaces, policies} {
		wg.Go(func() { informer.RunWithContext(ctx) })
	}
	syncCtx, stopSync := context.WithTimeout(ctx, 30*time.Second)
	synced := cache.WaitForCacheSync(syncCtx.Done(), podHandler.HasSynced, nsHandler.HasSynced, policyHandler.HasSynced)
	syncErr := syncCtx.Err()
	stopSync()
	if !synced {
		if ctx.Err() != nil {
			return nil
		}
		return fmt.Errorf("sync NetworkPolicy informers: %w", syncErr)
	}

	var conf subnet.Config
	select {
	case <-ctx.Done():
		return nil
	case conf = <-activate:
	}
	startup, stopStartup := context.WithTimeout(ctx, 30*time.Second)
	c, err := newController(node, conf)
	if err == nil {
		c.podLister = corelisters.NewPodLister(pods.GetIndexer())
		c.namespaceLister = corelisters.NewNamespaceLister(namespaces.GetIndexer())
		c.policyLister = networkinglisters.NewNetworkPolicyLister(policies.GetIndexer())
		// Initial notifications are covered by the first snapshot.
		select {
		case <-wake:
		default:
		}
		err = c.reconcile(startup, true)
	}
	if err == nil {
		err = startup.Err()
	}
	stopStartup()
	if ctx.Err() != nil {
		return nil
	}
	if err != nil {
		return fmt.Errorf("initialize NetworkPolicy: %w", err)
	}
	onReady()

	// shortcut: poll the local CNI registry; switch to a file watch if attach latency or node density warrants it.
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		changed := false
		select {
		case <-ctx.Done():
			return nil
		case <-wake:
			changed = true
		case <-ticker.C:
		}
		if err := c.reconcile(ctx, changed); err != nil && ctx.Err() == nil {
			klog.FromContext(ctx).Error(err, "Sync NetworkPolicy")
		}
	}
	return nil
}

func podPolicyChanged(old, next *core.Pod) bool {
	samePorts := func(a, b core.Container) bool {
		return slices.Equal(a.Ports, b.Ports) && restartableInit(a) == restartableInit(b)
	}
	return old.UID != next.UID ||
		old.Spec.NodeName != next.Spec.NodeName ||
		old.Status.PodIP != next.Status.PodIP ||
		terminalPod(old) != terminalPod(next) ||
		!maps.Equal(old.Labels, next.Labels) ||
		safePod(old) != safePod(next) ||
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
