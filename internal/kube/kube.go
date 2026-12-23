package kube

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"

	"go.yaml.in/yaml/v2"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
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

// RESTConfig 优先尝试 Pod 内的 ServiceAccount 配置，失败后再使用 kubeconfig。
func RESTConfig(kubeconfig string) (*rest.Config, error) {
	if _, err := os.Stat("/var/run/secrets/kubernetes.io/serviceaccount"); err == nil {
		config, err := rest.InClusterConfig()
		if err == nil {
			klog.V(2).InfoS("Using in-cluster Kubernetes configuration")
			return config, nil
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

	klog.V(2).InfoS("Using kubeconfig")
	return config, nil
}

func NewClient(kubeconfig string, fail context.CancelCauseFunc) (kubernetes.Interface, error) {
	config, err := RESTConfig(kubeconfig)
	if err != nil {
		return nil, err
	}
	if fail != nil {
		config.Wrap(func(next http.RoundTripper) http.RoundTripper {
			return nodeAuthTransport{RoundTripper: next, fail: fail}
		})
	}
	client, err := kubernetes.NewForConfig(config)
	if err != nil {
		return nil, fmt.Errorf("create Kubernetes client: %w", err)
	}
	return client, nil
}

type nodeAuthTransport struct {
	http.RoundTripper
	fail context.CancelCauseFunc
}

func (t nodeAuthTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.RoundTripper.RoundTrip(req)
	if err == nil && req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/api/v1/nodes") && (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) {
		verb := "list"
		if req.URL.Query().Get("watch") == "true" {
			verb = "watch"
		}
		t.fail(fmt.Errorf("%s nodes: HTTP %d", verb, resp.StatusCode))
	}
	return resp, err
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
