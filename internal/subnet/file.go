// Modified for XNet.

package subnet

import (
	"encoding/json"
	"os"
	"path/filepath"
)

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
