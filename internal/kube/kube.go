// Modified for XNet.

package kube

import (
	"context"
	"fmt"
	"os"

	"go.yaml.in/yaml/v2"
	apiv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

type ClusterConfig struct {
	Networking struct {
		PodSubnet     string `yaml:"podSubnet"`
		ServiceSubnet string `yaml:"serviceSubnet"`
	}
}

func GetClientSet(kubeconfig string) (*kubernetes.Clientset, error) {
	fmt.Printf("Try to get client set.\n")
	// in-cluster
	if _, err := os.Stat("/var/run/secrets/kubernetes.io/serviceaccount"); err == nil {
		fmt.Printf("Found k8s serviceaccount, try...\n")
		config, err := rest.InClusterConfig()
		if err == nil {
			clientset, err := kubernetes.NewForConfig(config)
			if err == nil {
				fmt.Printf("Get InClusterConfig success, use serviceaccount.\n")
				return clientset, nil
			}
		}
		fmt.Printf("Get InClusterConfig fail, try kubeconfig\n")
	}

	fmt.Printf("use kubeconfig\n")
	// 如果输入了kubeconfig参数，就使用用户指定的，否则就用home目录的
	if kubeconfig != "" {
		if _, err := os.Stat(kubeconfig); err != nil {
			return nil, fmt.Errorf("Cannot access kubeconfig file %v\n", kubeconfig)
		}
	}

	// 加载kubeconfig配置文件，因此第一个参数为空字符串
	config, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	if err != nil {
		return nil, fmt.Errorf("Cannot create client-go config\n")
	}

	fmt.Printf("Get clientset with kubeconfig success\n")
	// 实例化clientset对象
	return kubernetes.NewForConfig(config)
}

// 获取cluster配置
func GetClusterCIDR(clientset *kubernetes.Clientset) (*ClusterConfig, error) {
	conf := &ClusterConfig{}

	// kubectl get cm -n kube-system kubeadm-config
	cm, err := clientset.CoreV1().ConfigMaps("kube-system").Get(context.TODO(), "kubeadm-config", metav1.GetOptions{})
	if err == nil {
		err = yaml.Unmarshal([]byte(cm.Data["ClusterConfiguration"]), &conf)
		//fmt.Printf("Kubeadm ClusterConfiguration: %+v\n", conf)
		return conf, nil
	}

	return nil, fmt.Errorf("ERROR: no Kubeadm ClusterConfiguration found\n")
}

func WatchNodeCIDR(clientset *kubernetes.Clientset, onChange func(nodeName, podCIDR string)) error {
	// watch node配置
	fmt.Printf("Now watch nodes...\n")
	nodeWatcher, err := clientset.CoreV1().Nodes().Watch(context.TODO(), metav1.ListOptions{})
	if err != nil {
		return err
	}

	go func() {
		for event := range nodeWatcher.ResultChan() {
			p, ok := event.Object.(*apiv1.Node)
			if !ok {
				fmt.Printf("unexpected type\n")
				continue
			}
			onChange(p.ObjectMeta.Name, p.Spec.PodCIDR)
		}
	}()
	return nil
}
