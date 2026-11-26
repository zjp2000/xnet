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
	// Preserve the delegate defaults for subnet files without an explicit mode.
	if conf.Master.Mode == "" {
		switch conf.Master.Type {
		case "macvlan":
			conf.Master.Mode = "bridge"
		case "ipvlan":
			conf.Master.Mode = "l2"
		}
	}
	if err := conf.ValidateMode(); err != nil {
		return nil, fmt.Errorf("invalid xnet subnet file: %w", err)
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
	// 在同一目录写临时文件再原子替换，避免并发执行的 CNI 读到半写入的 JSON。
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
