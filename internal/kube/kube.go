// Modified for XNet.

package kube

import (
	"context"
	"fmt"
	"os"
	"slices"
	"time"

	"go.yaml.in/yaml/v2"
	apiv1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/klog/v2"
)

type ClusterConfig struct {
	Networking struct {
		PodSubnet     string `yaml:"podSubnet"`
		ServiceSubnet string `yaml:"serviceSubnet"`
	}
}

// GetClientSet 优先尝试 Pod 内的 ServiceAccount 配置，失败后再使用 kubeconfig。
func GetClientSet(kubeconfig string) (*kubernetes.Clientset, error) {
	if _, err := os.Stat("/var/run/secrets/kubernetes.io/serviceaccount"); err == nil {
		config, err := rest.InClusterConfig()
		if err == nil {
			var clientset *kubernetes.Clientset
			clientset, err = kubernetes.NewForConfig(config)
			if err == nil {
				klog.V(2).InfoS("Using in-cluster Kubernetes configuration")
				return clientset, nil
			}
		}
		klog.V(2).InfoS("In-cluster Kubernetes configuration failed; falling back to kubeconfig", "err", err)
	}

	if kubeconfig != "" {
		if _, err := os.Stat(kubeconfig); err != nil {
			return nil, fmt.Errorf("access kubeconfig %q: %w", kubeconfig, err)
		}
	}

	config, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	if err != nil {
		return nil, fmt.Errorf("load kubeconfig: %w", err)
	}

	clientset, err := kubernetes.NewForConfig(config)
	if err != nil {
		return nil, err
	}
	klog.V(2).InfoS("Using kubeconfig")
	return clientset, nil
}

func GetClusterCIDR(ctx context.Context, client kubernetes.Interface) (*ClusterConfig, error) {
	cm, err := client.CoreV1().ConfigMaps("kube-system").Get(ctx, "kubeadm-config", metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("get kube-system/kubeadm-config: %w", err)
	}
	var conf ClusterConfig
	if err := yaml.Unmarshal([]byte(cm.Data["ClusterConfiguration"]), &conf); err != nil {
		return nil, fmt.Errorf("parse kubeadm ClusterConfiguration: %w", err)
	}
	if conf.Networking.PodSubnet == "" || conf.Networking.ServiceSubnet == "" {
		return nil, fmt.Errorf("kubeadm ClusterConfiguration needs networking.podSubnet and networking.serviceSubnet")
	}
	return &conf, nil
}

// WatchNodeCIDR 串行回调本节点的初始及后续 PodCIDR，避免并发更新同一套网络资源。
func WatchNodeCIDR(ctx context.Context, client kubernetes.Interface, nodeName string, onChange func(string) error) error {
	var seen bool
	var cidr string
	return watchNodes(ctx, client, nodeName, func(lister corelisters.NodeLister) error {
		node, err := lister.Get(nodeName)
		if apierrors.IsNotFound(err) {
			if seen {
				return fmt.Errorf("node %q deleted", nodeName)
			}
			return fmt.Errorf("node %q not found", nodeName)
		}
		if err != nil {
			return err
		}
		if seen && cidr == node.Spec.PodCIDR {
			return nil
		}
		seen, cidr = true, node.Spec.PodCIDR
		return onChange(cidr)
	})
}

// WatchNodes 串行协调已同步的全量 Node 快照（节点对象只读）。重连、重新 List 和删除事件均使用最新缓存。
func WatchNodes(ctx context.Context, client kubernetes.Interface, onChange func([]*apiv1.Node) error) error {
	return watchNodes(ctx, client, "", func(lister corelisters.NodeLister) error {
		nodes, err := lister.List(labels.Everything())
		if err != nil {
			return err
		}
		return onChange(nodes)
	})
}

func watchNodes(ctx context.Context, client kubernetes.Interface, nodeName string, reconcile func(corelisters.NodeLister) error) error {
	watchCtx, cancel := context.WithCancelCause(ctx)
	factory := informers.NewSharedInformerFactory(client, 0)
	defer func() {
		cancel(nil)
		factory.Shutdown()
	}()

	nodes := client.CoreV1().Nodes()
	var selector string
	target := "nodes"
	if nodeName != "" {
		selector = fields.OneTermEqualSelector("metadata.name", nodeName).String()
		target = fmt.Sprintf("node %q", nodeName)
	}
	// Informer 会重试请求失败，但权限错误应让 xnetd 退出而不是一直等待。
	stopOnAuthError := func(verb string, err error) {
		if apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err) {
			cancel(fmt.Errorf("%s %s: %w", verb, target, err))
		}
	}
	lw := &cache.ListWatch{
		ListWithContextFunc: func(ctx context.Context, options metav1.ListOptions) (runtime.Object, error) {
			options.FieldSelector = selector
			list, err := nodes.List(ctx, options)
			stopOnAuthError("list", err)
			return list, err
		},
		WatchFuncWithContext: func(ctx context.Context, options metav1.ListOptions) (watch.Interface, error) {
			options.FieldSelector = selector
			stream, err := nodes.Watch(ctx, options)
			stopOnAuthError("watch", err)
			return stream, err
		},
	}
	// 使用自定义 ListWatch，在 WatchList 回退前也能捕获权限错误。
	informer := factory.InformerFor(&apiv1.Node{}, func(_ kubernetes.Interface, resyncPeriod time.Duration) cache.SharedIndexInformer {
		return cache.NewSharedIndexInformer(cache.ToListWatcherWithWatchListSemantics(lw, client), &apiv1.Node{}, resyncPeriod, cache.Indexers{})
	})
	lister := corelisters.NewNodeLister(informer.GetIndexer())

	// 事件只负责通知，慢速网络更新期间的多个通知合并成一次最新快照协调。
	changes := make(chan struct{}, 1)
	notify := func() {
		select {
		case changes <- struct{}{}:
		default:
		}
	}
	handler, err := informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(any) { notify() },
		UpdateFunc: func(oldObj, newObj any) {
			old, new := oldObj.(*apiv1.Node), newObj.(*apiv1.Node)
			if old.Spec.PodCIDR != new.Spec.PodCIDR || (nodeName == "" && !slices.Equal(old.Status.Addresses, new.Status.Addresses)) {
				notify()
			}
		},
		DeleteFunc: func(any) { notify() },
	})
	if err != nil {
		return err
	}
	factory.Start(watchCtx.Done())
	if cache.WaitForCacheSync(watchCtx.Done(), handler.HasSynced) {
		notify() // 空的初始列表也需要协调。
		for watchCtx.Err() == nil {
			select {
			case <-watchCtx.Done():
			case <-changes:
				if watchCtx.Err() == nil {
					if err := reconcile(lister); err != nil {
						return err
					}
				}
			}
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return context.Cause(watchCtx)
}
