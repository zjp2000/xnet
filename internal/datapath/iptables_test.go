package datapath

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/coreos/go-iptables/iptables"

	"github.com/zjp2000/xnet/internal/subnet"
)

func TestUpdateIptablesRepairsExistingChain(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "iptables")
	script := `#!/bin/sh
case "$1 $3 $4 $5" in
  "--version   ") echo "iptables v1.8.9 (nf_tables)" ;;
  "-t -S XNET-PREROUTING 1") exit 0 ;;
  "-t -S XNET-PREROUTING --wait")
    echo "-N XNET-PREROUTING"
    if [ "$state" != empty ]; then echo "-A XNET-PREROUTING example"; fi ;;
  "-t -C XNET-PREROUTING -s")
    [ "$6" = "172.24.7.0/24" ] && [ "$state" != stale ] ;;
  "-t -C PREROUTING -j") [ "$state" = complete ] ;;
  "-t -N XNET-PREROUTING --wait") exit 1 ;;
  "-t -A XNET-PREROUTING -s")
    [ "$6" = "172.24.7.0/24" ] && echo append >> "$events" ;;
  "-t -F XNET-PREROUTING --wait") echo flush >> "$events" ;;
  "-t -I PREROUTING 1") echo jump >> "$events" ;;
  "-t -S XNET-POSTROUTING 1") exit 1 ;;
  *) echo "unexpected command: $*" >&2; exit 2 ;;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	conf := subnet.Config{NodeCIDR: "172.24.7.0/24", ServiceCIDR: "172.23.0.0/24"}
	for _, tt := range []struct{ state, want string }{
		{"empty", "flush append jump"},
		{"stale", "flush append jump"},
		{"missing-jump", "jump"},
		{"complete", ""},
	} {
		t.Run(tt.state, func(t *testing.T) {
			log := filepath.Join(t.TempDir(), "events")
			if err := os.WriteFile(log, nil, 0600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("state", tt.state)
			t.Setenv("events", log)
			ipt, err := iptables.New(iptables.Path(bin))
			if err != nil {
				t.Fatal(err)
			}
			if err := updateIptables(ipt, conf); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(log)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(strings.Fields(string(data)), " "); got != tt.want {
				t.Fatalf("mutations = %q, want %q", got, tt.want)
			}
		})
	}
}
