package endpoint

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
)

// Acknowledge publishes an ACK only for the current registration.
func Acknowledge(path string, ep Endpoint, ack string) error {
	return withRegistryLock(filepath.Dir(path), func() error {
		return acknowledge(path, ep, ack, os.WriteFile)
	})
}

func acknowledge(path string, ep Endpoint, ack string, write func(string, []byte, os.FileMode) error) error {
	ackPath := path + ".ready"
	current := func() (bool, error) {
		data, err := os.ReadFile(path + ".json")
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		var record Endpoint
		if err := json.Unmarshal(data, &record); err != nil {
			return false, err
		}
		return record == ep, nil
	}
	// DEL removes the registration before the acknowledgement. Check both sides of
	// the write so a concurrent DEL cannot leave a stale acknowledgement behind.
	if ok, err := current(); !ok || err != nil {
		return err
	}
	previous, _ := os.ReadFile(ackPath)
	if string(previous) == ack {
		return nil
	}
	if err := write(ackPath, []byte(ack), 0600); err != nil {
		return err
	}
	if ok, err := current(); !ok || err != nil {
		// Never remove a replacement's acknowledgement.
		written, removeErr := os.ReadFile(ackPath)
		if removeErr == nil && string(written) == ack {
			removeErr = os.Remove(ackPath)
		}
		if errors.Is(removeErr, os.ErrNotExist) {
			removeErr = nil
		}
		return errors.Join(err, removeErr)
	}
	return nil
}
