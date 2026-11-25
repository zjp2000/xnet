// Modified for XNet.

package main

import (
	"io/ioutil"
	"os"
	"path/filepath"
)

func saveContNetConf(containerID, dataDir string, netconf []byte) (string, error) {
	if err := os.MkdirAll(dataDir, 0700); err != nil {
		return "", err
	}
	path := filepath.Join(dataDir, containerID)
	return path, ioutil.WriteFile(path, netconf, 0600)
}

// consumeContNetConf 先读取缓存，将是否删除缓存留给 DEL 收尾时决定。
func consumeContNetConf(containerID, dataDir string) (func(error), []byte, error) {
	path := filepath.Join(dataDir, containerID)
	cleanup := func(err error) {
		if err == nil {
			// 删除缓存失败不改变 DEL 的返回结果。
			_ = os.Remove(path)
		}
	}
	netConfBytes, err := ioutil.ReadFile(path)
	return cleanup, netConfBytes, err
}
