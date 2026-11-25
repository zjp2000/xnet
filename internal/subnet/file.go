// Modified for XNet.

package subnet

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// ReadConf reads and checks the shared subnet configuration.
func ReadConf(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	conf := &Config{}
	if err := json.Unmarshal(data, conf); err != nil {
		return nil, fmt.Errorf("failed to parse netconf: %v", err)
	}

	if conf.PodCIDR == "" || conf.NodeCIDR == "" {
		return nil, fmt.Errorf("invalid xnet subnet file, no PodCIDR/NodeCIDR found")
	}
	if conf.Master.Type == "" {
		return nil, fmt.Errorf("invalid xnet subnet file, no 'type' field found")
	}
	if conf.Master.Master == "" {
		return nil, fmt.Errorf("invalid xnet subnet file, no 'master' field found")
	}

	return conf, nil
}

func WriteConf(path string, conf Config) error {
	data, err := json.Marshal(conf)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	// Publish the whole JSON at once for concurrent CNI readers.
	f, err := os.CreateTemp(dir, ".subnet-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, writeErr := f.Write(data)
	closeErr := f.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), path)
}
