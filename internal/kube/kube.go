// Modified for XNet.

package kube

import (
	"context"
	"fmt"
	"os"

	"go.yaml.in/yaml/v2"
	apiv1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/clientcmd"
	watchtools "k8s.io/client-go/tools/watch"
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
	return watchNodes(ctx, client, nodeName, func(store cache.Store) (bool, error) {
		_, found, err := store.GetByKey(nodeName)
		if err == nil && !found {
			err = fmt.Errorf("node %q not found", nodeName)
		}
		return false, err
	}, func(event watch.Event) (bool, error) {
		node, ok := event.Object.(*apiv1.Node)
		if !ok {
			return false, fmt.Errorf("watch node %q: unexpected object %T", nodeName, event.Object)
		}
		if node.Name != nodeName {
			return false, nil
		}
		if event.Type == watch.Deleted {
			return false, fmt.Errorf("node %q deleted", nodeName)
		}
		return false, onChange(node.Spec.PodCIDR)
	})
}

// WatchNodes 串行协调已同步的全量 Node 快照。重连、重新 List 和删除事件均使用最新缓存。
func WatchNodes(ctx context.Context, client kubernetes.Interface, onChange func([]*apiv1.Node) error) error {
	var store cache.Store
	apply := func() (bool, error) {
		var nodes []*apiv1.Node
		for _, obj := range store.List() {
			nodes = append(nodes, obj.(*apiv1.Node))
		}
		return false, onChange(nodes)
	}
	return watchNodes(ctx, client, "", func(s cache.Store) (bool, error) {
		store = s
		return apply()
	}, func(watch.Event) (bool, error) {
		return apply()
	})
}

func watchNodes(ctx context.Context, client kubernetes.Interface, nodeName string, precondition watchtools.PreconditionFunc, onEvent watchtools.ConditionFunc) error {
	watchCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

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
	_, err := watchtools.UntilWithSync(watchCtx, lw, &apiv1.Node{}, precondition, onEvent)
	if watchCtx.Err() != nil && wait.Interrupted(err) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return context.Cause(watchCtx)
	}
	return err
}
