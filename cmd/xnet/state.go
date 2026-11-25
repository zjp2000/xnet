// Adapted from Glue for XNet (see README.md).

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

func consumeContNetConf(containerID, dataDir string) (func(error), []byte, error) {
	path := filepath.Join(dataDir, containerID)
	cleanup := func(err error) {
		if err == nil {
			// Ignore errors when removing - Per spec safe to continue during DEL
			_ = os.Remove(path)
		}
	}
	netConfBytes, err := ioutil.ReadFile(path)
	return cleanup, netConfBytes, err
}
