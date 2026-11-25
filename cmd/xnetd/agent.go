// Adapted from Glue for XNet (see README.md).

package main

import (
	"encoding/json"
	"fmt"
	"io/ioutil"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/containernetworking/plugins/pkg/ip"

	"github.com/zjp2000/xnet/internal/subnet"
)

var subnetConf subnet.Config

func run() {
	fmt.Printf("XNet v0.1\n")

	//监听指定信号 ctrl+c kill
	c := make(chan os.Signal, 1)
	signal.Notify(c, syscall.SIGHUP, syscall.SIGINT, syscall.SIGTERM, syscall.SIGQUIT)
	go func() {
		for s := range c {
			tearDown(s)
		}
	}()

	// 根据环境变量取值决定是否拷贝文件
	env := os.Getenv("XNET_FILES_TO_COPY_ON_BOOT")
	//fmt.Printf("env XNET_FILES_TO_COPY_ON_BOOT = %v\n", env)
	if env != "" {
		fmt.Printf("Copy file on boot...\n")
		filesToRCopy := strings.Split(env, ",")
		for _, pair := range filesToRCopy {
			kv := strings.Split(pair, ":")
			if len(kv) != 2 {
				fmt.Printf("Invalid args in env XNET_FILES_TO_COPY_ON_BOOT, arg = %s, skip\n", filesToRCopy)
				continue
			}

			os.Remove(kv[1])
			err := copyFile(kv[0], kv[1])
			if err != nil {
				fmt.Printf("ERROR: %v\n", err)
			}
		}
	}

	// 基础配置
	if err := sysconfig(); err != nil {
		fmt.Printf("%vl\n", err)
		return
	}

	// 参数解析
	if err := parseArg(); err != nil {
		fmt.Printf("%vl\n", err)
		return
	}

	// 获取cluster配置，优先使用用户参数中指定的网络配置
	fmt.Printf("Parse podCIDR\n")
	subnetConf.PodCIDR = *argPodCIDR
	subnetConf.ServiceCIDR = *argServiceCIDR
	subnetConf.NodeCIDR = *argNodeCIDR

	if subnetConf.PodCIDR != "" {
		fmt.Printf("Use user defined CIDR:\n")
		fmt.Printf("    podCIDR is %v\n", subnetConf.PodCIDR)
		fmt.Printf("    serviceCIDR is %v\n", subnetConf.ServiceCIDR)
		fmt.Printf("    nodeCIDR is %v\n", subnetConf.NodeCIDR)

		showXNetRunning(&subnetConf)
		UpdateXNetConf()
	} else {
		// 获取 clientset
		clientset, err := getClientSet()
		if err != nil {
			fmt.Printf("Error: getClientSet fail\n")
			return
		}

		conf, err := getClusterCIDR(clientset)
		if err != nil {
			fmt.Printf("Error: getKubeAdminConfig fail\n")
			return
		}

		subnetConf.PodCIDR = conf.Networking.PodSubnet
		subnetConf.ServiceCIDR = conf.Networking.ServiceSubnet

		fmt.Printf("Use Kubernetes configed CIDR:\n")
		fmt.Printf("    podCIDR is %v\n", subnetConf.PodCIDR)
		fmt.Printf("    serviceCIDR is %v\n", subnetConf.ServiceCIDR)

		if err := watchNodeCIDR(clientset); err != nil {
			fmt.Printf("Error: Get pod list fail!!!\n")
			return
		}
	}

	MainLoop()
	return
}

func showXNetRunning(g *subnet.Config) {
	fmt.Printf("XNet running info: \n")
	fmt.Printf("    kubeconfig file     : %s\n", *argKubeconfig)
	fmt.Printf("    xnet subnet file    : %s\n", *argSubnetFile)
	fmt.Printf("    pod CIDR            : %s\n", g.PodCIDR)
	fmt.Printf("    service CIDR        : %s\n", g.ServiceCIDR)
	fmt.Printf("    node CIDR           : %s\n", g.NodeCIDR)
	fmt.Printf("    stick to CNI plugin :\n")
	fmt.Printf("        type   = %v\n", g.Master.Type)
	fmt.Printf("        master = %v\n", g.Master.Master)
	fmt.Printf("        mode   = %v\n", g.Master.Mode)
	fmt.Printf("    ipvlan default neigh mac : %s\n", g.DefaultNeighMac)
}

func writeSubnetConf(path string, conf subnet.Config) error {
	fmt.Printf("update subnet file : %v\n", path)

	// 处理文件
	subNetfileDir := filepath.Dir(path)
	if exist, err := FileExists(subNetfileDir); err != nil || !exist {
		if err := os.MkdirAll(subNetfileDir, 0700); err != nil {
			return fmt.Errorf("Error: create subnet dir [%s] fail\n", subNetfileDir)
		}
	}

	buf, _ := json.Marshal(conf)
	return ioutil.WriteFile(path, buf, 0600)
}

func UpdateXNetConf() {
	UpdateXNetDev(subnetConf)
	writeSubnetConf(*argSubnetFile, subnetConf)
}

func MainLoop() {
	fmt.Printf("Enter main loop\n")
	counter := 1
	for {
		time.Sleep(10 * time.Second)
		//fmt.Printf("Counter = %d\n", counter)
		counter++
	}
}

func sysconfig() error {
	err := ip.EnableIP4Forward()
	if err != nil {
		return fmt.Errorf("Could not enable IPv4 forwarding: %v", err)
	}
	return nil
}

func tearDown(s os.Signal) {
	switch s {
	case syscall.SIGHUP, syscall.SIGINT, syscall.SIGTERM, syscall.SIGQUIT:
		fmt.Printf("\n\nReceived %s, cleaning resources...\n", s)
		CleanDevices()
		CleanIptables()
		CleanTcConfig()

		// 清理待删除的文件
		fmt.Printf("delete subnet file %v\n", *argSubnetFile)
		os.Remove(*argSubnetFile)

		env := os.Getenv("XNET_FILES_TO_COPY_ON_BOOT")
		//fmt.Printf("env XNET_FILES_TO_COPY_ON_BOOT = %v\n", env)
		if env != "" {
			fmt.Printf("Delete file on delete...\n")
			filesToRCopy := strings.Split(env, ",")
			for _, pair := range filesToRCopy {
				kv := strings.Split(pair, ":")
				if len(kv) != 2 {
					fmt.Printf("Invalid args in env XNET_FILES_TO_COPY_ON_BOOT, arg = %s, skip\n", filesToRCopy)
					continue
				}

				fmt.Printf("delete file %v\n", kv[1])
				err := os.Remove(kv[1])
				if err != nil {
					fmt.Printf("ERROR: %v\n", err)
				}
			}
		}

		os.Exit(0)
	default:
		fmt.Println("other signal", s)
	}
}

func copyFile(src string, dst string) error {
	fmt.Printf("copy %v to %v\n", src, dst)

	input, err := ioutil.ReadFile(src)
	if err != nil {
		fmt.Println(err)
		return fmt.Errorf("Read file %v err - %v", src, err)
	}

	err = ioutil.WriteFile(dst, input, 0755)
	if err != nil {
		return fmt.Errorf("creat file %v err - %v", dst, err)
	}
	return nil
}

func FileExists(path string) (bool, error) {
	_, err := os.Stat(path)
	if err == nil {
		return true, nil
	}
	//isnotexist来判断，是不是不存在的错误
	if os.IsNotExist(err) { //如果返回的错误类型使用os.isNotExist()判断为true，说明文件或者文件夹不存在
		return false, nil
	}
	return false, err //如果有错误了，但是不是不存在的错误，所以把这个错误原封不动的返回
}
