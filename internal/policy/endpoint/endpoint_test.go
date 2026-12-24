package endpoint

import (
	"encoding/json"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func mustRecordName(t *testing.T, id string, ep Endpoint) string {
	t.Helper()
	name, err := RecordName(id, ep)
	if err != nil {
		t.Fatal(err)
	}
	return name
}

func TestRecordName(t *testing.T) {
	ep := Endpoint{Namespace: "team-a", Name: "web.v2", UID: "uid"}
	name := mustRecordName(t, "sandbox", ep)
	if !strings.HasPrefix(name, "team-a_web.v2_") || name == mustRecordName(t, "other-sandbox", ep) {
		t.Fatalf("expected a readable name scoped to the sandbox, got %q", name)
	}
}

func TestRecordNameTruncatesLongPodName(t *testing.T) {
	ep := Endpoint{Namespace: strings.Repeat("a", 63), Name: strings.Repeat("web.", 62) + "web", UID: "uid"}
	name := mustRecordName(t, "sandbox", ep)
	if len(name+".ready") != 255 || !strings.HasPrefix(name, ep.Namespace+"_web.") {
		t.Fatalf("expected a readable name within the filename limit, got %q", name)
	}
	if err := Forget(t.TempDir(), "sandbox", name); err != nil {
		t.Fatal(err)
	}
}

func TestRecordNameRejectsInvalidIdentity(t *testing.T) {
	for _, tt := range []struct{ id, ns, pod, uid string }{
		{"sandbox", "demo", "../../outside", "uid"}, {"sandbox", "bad_name", "web", "uid"},
		{"sandbox", "demo", "web", ""}, {"", "demo", "web", "uid"}, {"../outside", "demo", "web", "uid"},
	} {
		if name, err := RecordName(tt.id, Endpoint{Namespace: tt.ns, Name: tt.pod, UID: tt.uid}); err == nil {
			t.Errorf("accepted invalid identity %+v as %q", tt, name)
		}
	}
}

func TestReadRecordValidatesContainerOwnership(t *testing.T) {
	dir := t.TempDir()
	const containerID = "sandbox"
	ep := Endpoint{Namespace: "demo", Name: "web", UID: "uid", NetNS: "/netns/test", IfName: "eth0",
		IP: netip.MustParseAddr("10.0.0.2"), Ticket: "ticket"}
	record := mustRecordName(t, containerID, ep)
	data, err := json.Marshal(ep)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, record+".json")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	got, err := ReadRecord(dir, containerID, record)
	if err != nil || got.UID != ep.UID || got.IP != ep.IP {
		t.Fatalf("ReadRecord = %+v, %v", got, err)
	}
	if _, err := ReadRecord(dir, "another-container", record); err == nil {
		t.Fatal("record ownership mismatch accepted")
	}
	if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadRecord(dir, containerID, record); err == nil {
		t.Fatal("corrupt record accepted")
	}
}

func TestReadAndForgetCurrentRecords(t *testing.T) {
	dir := t.TempDir()
	ep := Endpoint{Namespace: "demo", Name: "web", UID: "uid", NetNS: "/netns/test", IfName: "eth0",
		IP: netip.MustParseAddr("10.0.0.2"), Ticket: "ticket"}
	old, current := mustRecordName(t, "old", ep), mustRecordName(t, "new", ep)
	for _, name := range []string{old, current, recordID("ignored"), "unrelated"} {
		if name == current {
			ep.UID = "replacement"
		}
		data, err := json.Marshal(ep)
		if err != nil {
			t.Fatal(err)
		}
		for _, suffix := range []string{".json", ".ready"} {
			if err := os.WriteFile(filepath.Join(dir, name+suffix), data, 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	// A .json-shaped symlink is not a registration.
	if err := os.Symlink(current+".json", filepath.Join(dir, mustRecordName(t, "symlink", ep)+".json")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"", "../" + old, current, recordID("old"), "bad_name_here_" + recordID("old")} {
		if err := Forget(dir, "old", name); err == nil {
			t.Errorf("accepted invalid record %q", name)
		}
	}
	records, err := Read(dir)
	if err != nil || len(records) != 2 || records[filepath.Join(dir, current)].UID != "replacement" {
		t.Fatalf("expected both current records, got %v, %v", records, err)
	}
	for range 2 {
		if err := Forget(dir, "old", old); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, old+".ready")); !os.IsNotExist(err) {
		t.Fatalf("old acknowledgement remains: %v", err)
	}
	records, err = Read(dir)
	if err != nil || len(records) != 1 || records[filepath.Join(dir, current)].UID != "replacement" {
		t.Fatalf("old DEL affected the replacement: %v, %v", records, err)
	}
	if err := os.WriteFile(filepath.Join(dir, current+".json"), []byte(`{"Name":"different"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Read(dir); err == nil {
		t.Fatal("accepted invalid endpoint JSON")
	}
}
