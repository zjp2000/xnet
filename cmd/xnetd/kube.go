// Adapted from Glue for XNet (see README.md).

package main

import (
	"context"
	"fmt"
	"os"

	yaml "gopkg.in/yaml.v2"
	apiv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

type CMClusterConfig struct {
	Networking struct {
		PodSubnet     string `yaml:"podSubnet"`
		ServiceSubnet string `yaml:"serviceSubnet"`
	}
}

func getClientSet() (*kubernetes.Clientset, error) {
	fmt.Printf("Try to get client set.\n")
	// in-cluster
	saok, err := FileExists("/var/run/secrets/kubernetes.io/serviceaccount")
	if err == nil && saok {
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
	if *argKubeconfig != "" {
		if exist, err := FileExists(*argKubeconfig); err != nil || !exist {
			return nil, fmt.Errorf("Cannot access kubeconfig file %v\n", *argKubeconfig)
		}
	}

	// 加载kubeconfig配置文件，因此第一个参数为空字符串
	config, err := clientcmd.BuildConfigFromFlags("", *argKubeconfig)
	if err != nil {
		return nil, fmt.Errorf("Cannot create client-go config\n")
	}

	fmt.Printf("Get clientset with kubeconfig success\n")
	// 实例化clientset对象
	return kubernetes.NewForConfig(config)
}

// 获取cluster配置
func getClusterCIDR(clientset *kubernetes.Clientset) (*CMClusterConfig, error) {
	conf := &CMClusterConfig{}

	// kubectl get cm -n kube-system kubeadm-config
	cm, err := clientset.CoreV1().ConfigMaps("kube-system").Get(context.TODO(), "kubeadm-config", metav1.GetOptions{})
	if err == nil {
		err = yaml.Unmarshal([]byte(cm.Data["ClusterConfiguration"]), &conf)
		//fmt.Printf("Kubeadm ClusterConfiguration: %+v\n", conf)
		return conf, nil
	}

	return nil, fmt.Errorf("ERROR: no Kubeadm ClusterConfiguration found\n")
}

func watchNodeCIDR(clientset *kubernetes.Clientset) error {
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
			}
			//fmt.Printf("Node Name is %+v\n", p.ObjectMeta.Name)
			hn, _ := os.Hostname()
			if p.ObjectMeta.Name != hn {
				continue
			}

			fmt.Printf("Node %+v changed\n", hn)
			if subnetConf.NodeCIDR == p.Spec.PodCIDR {
				continue
			}

			// POD CIDR有更新
			subnetConf.NodeCIDR = p.Spec.PodCIDR
			showXNetRunning(&subnetConf)
			UpdateXNetConf()
		}
	}()
	return nil
}
