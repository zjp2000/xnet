package endpoint

import (
	"encoding/json"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRecordName(t *testing.T) {
	ep := Endpoint{Namespace: "team-a", Name: "web.v2"}
	name := RecordName("sandbox", ep)
	if !strings.HasPrefix(name, "team-a_web.v2_") || name == RecordName("other-sandbox", ep) {
		t.Fatalf("expected a readable name scoped to the sandbox, got %q", name)
	}
	ep.Namespace = strings.Repeat("a", 63)
	ep.Name = strings.Repeat("web.", 62) + "web"
	if name := RecordName("sandbox", ep); len(name+".ready") != 255 || !strings.HasPrefix(name, ep.Namespace+"_web.") {
		t.Fatalf("expected a readable name within the filename limit, got %q", name)
	}
	ep.Name = "../../outside"
	if name := RecordName("sandbox", ep); name != recordHash("sandbox") {
		t.Fatalf("expected a hash-only name for unsafe metadata, got %q", name)
	}
}

func TestReadAndForgetLegacyAndReadableRecords(t *testing.T) {
	dir := t.TempDir()
	ep := Endpoint{Namespace: "demo", Name: "web", UID: "uid", NetNS: "/netns/test", IfName: "eth0",
		IP: netip.MustParseAddr("10.0.0.2"), Ticket: "ticket"}
	data, err := json.Marshal(ep)
	if err != nil {
		t.Fatal(err)
	}
	readable := RecordName("new", ep)
	for _, name := range []string{recordHash("old"), readable} {
		for _, suffix := range []string{".json", ".ready"} {
			if err := os.WriteFile(filepath.Join(dir, name+suffix), data, 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	records, err := Read(dir)
	if err != nil || len(records) != 2 || records[filepath.Join(dir, readable)] != ep || records[filepath.Join(dir, recordHash("old"))] != ep {
		t.Fatalf("expected both endpoint formats, got %v, %v", records, err)
	}
	if err := Forget(dir, "old", readable); err == nil {
		t.Fatal("must reject a cached name from another sandbox")
	}
	if err := Forget(dir, "new", "../"+readable); err == nil {
		t.Fatal("must reject paths instead of basenames")
	}
	if err := Forget(dir, "old", ""); err != nil {
		t.Fatal(err)
	}
	if err := Forget(dir, "new", readable); err != nil {
		t.Fatal(err)
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
		t.Fatalf("policy files remain after cleanup: %v, %v", files, err)
	}
}
