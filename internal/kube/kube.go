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
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
	corev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/klog/v2"
)

type ClusterConfig struct {
	Networking struct {
		PodSubnet     string `yaml:"podSubnet"`
		ServiceSubnet string `yaml:"serviceSubnet"`
	}
}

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

	// 如果输入了kubeconfig参数，就使用用户指定的，否则就用home目录的
	if kubeconfig != "" {
		if _, err := os.Stat(kubeconfig); err != nil {
			return nil, fmt.Errorf("access kubeconfig %q: %w", kubeconfig, err)
		}
	}

	// 加载kubeconfig配置文件，因此第一个参数为空字符串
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

// WatchNodeCIDR delivers the initial state and subsequent updates in the caller's goroutine.
func WatchNodeCIDR(ctx context.Context, client kubernetes.Interface, nodeName string, onChange func(string) error) error {
	nodes := client.CoreV1().Nodes()
	for {
		if err := watchNode(ctx, nodes, nodeName, onChange); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func watchNode(ctx context.Context, nodes corev1.NodeInterface, nodeName string, onChange func(string) error) error {
	options := metav1.ListOptions{FieldSelector: fields.OneTermEqualSelector("metadata.name", nodeName).String()}
	initial, err := nodes.List(ctx, options)
	if err != nil {
		return fmt.Errorf("list node %q: %w", nodeName, err)
	}
	i := slices.IndexFunc(initial.Items, func(node apiv1.Node) bool { return node.Name == nodeName })
	if i < 0 {
		return fmt.Errorf("node %q not found", nodeName)
	}
	if err := onChange(initial.Items[i].Spec.PodCIDR); err != nil {
		return err
	}

	// Start from the list version so changes during the initial apply are not missed.
	options.ResourceVersion = initial.ResourceVersion
	stream, err := nodes.Watch(ctx, options)
	if apierrors.IsResourceExpired(err) || apierrors.IsGone(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("watch node %q: %w", nodeName, err)
	}
	defer stream.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case event, ok := <-stream.ResultChan():
			if !ok {
				return nil // The server can close a watch normally; re-list before resuming.
			}
			switch event.Type {
			case watch.Error:
				err := apierrors.FromObject(event.Object)
				if apierrors.IsResourceExpired(err) || apierrors.IsGone(err) {
					return nil
				}
				return fmt.Errorf("watch node %q: %w", nodeName, err)
			case watch.Added, watch.Modified, watch.Deleted:
				node, ok := event.Object.(*apiv1.Node)
				if !ok {
					return fmt.Errorf("watch node %q: unexpected object %T", nodeName, event.Object)
				}
				if node.Name != nodeName {
					continue
				}
				if event.Type == watch.Deleted {
					return fmt.Errorf("node %q deleted", nodeName)
				}
				if err := onChange(node.Spec.PodCIDR); err != nil {
					return err
				}
			}
		}
	}
}
