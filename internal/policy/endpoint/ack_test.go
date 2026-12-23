package endpoint

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeRecord(t *testing.T, base string, ep Endpoint) {
	t.Helper()
	data, err := json.Marshal(ep)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(base+".json", data, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestAcknowledgementDoesNotRecreateDeletedOrReplacedRegistration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "endpoint")
	ep := Endpoint{Ticket: "old"}
	for _, deleted := range []bool{true, false} {
		if !deleted {
			writeRecord(t, path, Endpoint{Ticket: "replacement"})
		}
		if err := Acknowledge(path, ep, "ok:old"); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(path + ".ready"); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("stale acknowledgement created: %v", err)
		}
	}
}

func TestAcknowledgementTicketAndIdempotence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "endpoint")
	ep := Endpoint{Ticket: "old"}
	writeRecord(t, path, ep)
	if err := Acknowledge(path, ep, "ok:old"); err != nil {
		t.Fatal(err)
	}
	ready := path + ".ready"
	if ack, err := os.ReadFile(ready); err != nil || string(ack) != "ok:old" {
		t.Fatalf("ack = %q, %v", ack, err)
	}
	mtime := time.Unix(60, 0)
	if err := os.Chtimes(ready, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	if err := Acknowledge(path, ep, "ok:old"); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(ready); err != nil || !info.ModTime().Equal(mtime) || info.Mode().Perm() != 0600 {
		t.Fatalf("identical ACK was rewritten or has wrong mode: %v, %v", info, err)
	}
	newEP := Endpoint{Ticket: "new"}
	writeRecord(t, path, newEP)
	const reject = "reject:new\nnot safe"
	if err := Acknowledge(path, newEP, reject); err != nil {
		t.Fatal(err)
	}
	if err := Acknowledge(path, ep, "ok:old"); err != nil {
		t.Fatal(err)
	}
	if ack, err := os.ReadFile(ready); err != nil || string(ack) != reject {
		t.Fatalf("old ACK overwrote the new rejection: %q, %v", ack, err)
	}
}

func TestAcknowledgementRegistrationChangesDuringWrite(t *testing.T) {
	for _, change := range []string{"Deleted", "Replaced", "ReplacedAndAcknowledged"} {
		t.Run(change, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "endpoint")
			old := Endpoint{Ticket: "old"}
			writeRecord(t, path, old)
			err := acknowledge(path, old, "ok:old", func(name string, data []byte, mode os.FileMode) error {
				if err := os.WriteFile(name, data, mode); err != nil {
					return err
				}
				if change == "Deleted" {
					return os.Remove(path + ".json")
				}
				writeRecord(t, path, Endpoint{Ticket: "new"})
				if change == "ReplacedAndAcknowledged" {
					return os.WriteFile(name, []byte("ok:new"), mode)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			ack, err := os.ReadFile(path + ".ready")
			if change == "ReplacedAndAcknowledged" {
				if err != nil || string(ack) != "ok:new" {
					t.Fatalf("cleanup removed the replacement ACK: %q, %v", ack, err)
				}
			} else if !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("stale ACK remained after write: %q, %v", ack, err)
			}
		})
	}
}
