package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSaveStatePermissionsAndNoReplace(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "state")
	path := statePath("container", dataDir)
	state, err := parseState(path, []byte(`{"type":"fake","extension":{"kept":true}}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := saveState(state); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(dataDir)
	if err != nil || info.Mode().Perm() != 0700 {
		t.Fatalf("state directory mode = %v, %v", info, err)
	}
	info, err = os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("state permissions = %o, want 600", info.Mode().Perm())
	}
	if err := saveState(state); err == nil {
		t.Fatal("saveState replaced an existing state")
	}
	files, err := os.ReadDir(dataDir)
	if err != nil || len(files) != 1 || files[0].Name() != "container" {
		t.Fatalf("temporary state file was left behind: %v, %v", files, err)
	}
	if err := removeState(state); err != nil {
		t.Fatal(err)
	}
	if err := removeState(state); err != nil {
		t.Fatalf("removing missing state: %v", err)
	}
}

func TestRemoveStateReportsNonEmptyDirectory(t *testing.T) {
	dir := t.TempDir()
	path := statePath("container", dir)
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "keep"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := removeState(&networkState{path: path}); err == nil {
		t.Fatal("removeState silently ignored a non-empty cache directory")
	}
}

func TestLoadStateCorruptionIsNotMissing(t *testing.T) {
	dir := t.TempDir()
	path := statePath("id", dir)
	if err := os.WriteFile(path, []byte(`{"type":`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadState("id", dir); err == nil || os.IsNotExist(err) {
		t.Fatalf("corrupt state error = %v", err)
	}
}
