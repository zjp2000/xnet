// Modified for XNet.

package subnet

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

func WriteConf(path string, conf Config) error {
	if _, err := os.Stat(filepath.Dir(path)); err != nil {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return fmt.Errorf("Error: create subnet dir [%s] fail\n", filepath.Dir(path))
		}
	}

	buf, _ := json.Marshal(conf)
	return os.WriteFile(path, buf, 0600)
}
