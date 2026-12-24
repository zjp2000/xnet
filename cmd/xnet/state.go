package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

type networkState struct {
	path         string
	raw          []byte
	pluginType   string
	policyDir    string
	policyRecord string
}

func statePath(containerID, dataDir string) string {
	return filepath.Join(dataDir, containerID)
}

func parseState(path string, raw []byte) (*networkState, error) {
	var conf struct {
		Type         string `json:"type"`
		PolicyDir    string `json:"xnetPolicyDir"`
		PolicyRecord string `json:"xnetPolicyRecord"`
	}
	if err := json.Unmarshal(raw, &conf); err != nil {
		return nil, fmt.Errorf("parse CNI state: %w", err)
	}
	if conf.Type == "" {
		return nil, errors.New("parse CNI state: delegate type is missing")
	}
	if (conf.PolicyDir == "") != (conf.PolicyRecord == "") {
		return nil, errors.New("parse CNI state: policy directory and record must be set together")
	}
	return &networkState{path: path, raw: raw, pluginType: conf.Type, policyDir: conf.PolicyDir, policyRecord: conf.PolicyRecord}, nil
}

func loadState(containerID, dataDir string) (*networkState, error) {
	path := statePath(containerID, dataDir)
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read CNI state %s: %w", path, err)
	}
	state, err := parseState(path, raw)
	if err != nil {
		return nil, fmt.Errorf("load CNI state %s: %w", path, err)
	}
	return state, nil
}

func saveState(state *networkState) (retErr error) {
	if err := os.MkdirAll(filepath.Dir(state.path), 0700); err != nil {
		return fmt.Errorf("create CNI state directory: %w", err)
	}
	if _, err := os.Lstat(state.path); err == nil {
		return fmt.Errorf("CNI state already exists at %s; complete the previous DEL before ADD", state.path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("check existing CNI state: %w", err)
	}

	f, err := os.CreateTemp(filepath.Dir(state.path), ".xnet-state-*")
	if err != nil {
		return fmt.Errorf("create temporary CNI state: %w", err)
	}
	tmp := f.Name()
	defer func() {
		if err := os.Remove(tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
			retErr = errors.Join(retErr, fmt.Errorf("remove temporary CNI state: %w", err))
		}
	}()
	if chmodErr := f.Chmod(0600); chmodErr != nil {
		return fmt.Errorf("set CNI state permissions: %w", errors.Join(chmodErr, f.Close()))
	}
	n, writeErr := f.Write(state.raw)
	if writeErr == nil && n != len(state.raw) {
		writeErr = io.ErrShortWrite
	}
	if err := errors.Join(writeErr, f.Close()); err != nil {
		return fmt.Errorf("write CNI state: %w", err)
	}
	if err := unix.Renameat2(unix.AT_FDCWD, tmp, unix.AT_FDCWD, state.path, unix.RENAME_NOREPLACE); err != nil {
		if errors.Is(err, unix.EEXIST) {
			return fmt.Errorf("CNI state already exists at %s; complete the previous DEL before ADD", state.path)
		}
		return fmt.Errorf("publish CNI state: %w", err)
	}
	return nil
}

func removeState(state *networkState) error {
	if err := os.Remove(state.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove CNI state %s: %w", state.path, err)
	}
	return nil
}
