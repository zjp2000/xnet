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
egress="-s 172.24.7.0/24 -o eth0 ! -d 172.24.0.0/21 -m addrtype ! --src-type LOCAL -m conntrack ! --ctorigdst 172.23.0.0/24 -j MASQUERADE"
service="-s 172.24.7.0/24 -d 172.24.7.0/24 -o xnet -m conntrack --ctorigdst 172.23.0.0/24 -j MASQUERADE"
case "$*" in
  "--version") echo "iptables v1.8.9 (nf_tables)" ;;
  "-t nat -S XNET-PREROUTING 1 --wait") [ "$state" = legacy ] ;;
  "-t nat -C PREROUTING -j XNET-PREROUTING --wait") [ "$state" = legacy ] ;;
  "-t nat -D PREROUTING -j XNET-PREROUTING --wait") echo delete-jump >> "$events" ;;
  "-t nat -F XNET-PREROUTING --wait") echo flush-legacy >> "$events" ;;
  "-t nat -X XNET-PREROUTING --wait") echo delete-chain >> "$events" ;;
  "-t nat -S XNET-POSTROUTING 1 --wait") [ "$state" != absent ] ;;
  "-t nat -S XNET-POSTROUTING --wait")
    echo "-N XNET-POSTROUTING"
    if [ "$state" != empty ]; then
      echo "-A XNET-POSTROUTING $egress"
      echo "-A XNET-POSTROUTING $service"
    fi ;;
  "-t nat -C XNET-POSTROUTING $egress --wait") [ "$state" != stale ] ;;
  "-t nat -C XNET-POSTROUTING $service --wait") [ "$state" != stale ] ;;
  "-t nat -C POSTROUTING -j XNET-POSTROUTING --wait") [ "$state" = complete ] || [ "$state" = legacy ] ;;
  "-t nat -N XNET-POSTROUTING --wait")
    if [ "$state" != absent ]; then exit 1; fi
    echo create >> "$events" ;;
  "-t nat -A XNET-POSTROUTING $egress --wait") echo egress >> "$events" ;;
  "-t nat -A XNET-POSTROUTING $service --wait") echo service >> "$events" ;;
  "-t nat -F XNET-POSTROUTING --wait") echo flush >> "$events" ;;
  "-t nat -A POSTROUTING -j XNET-POSTROUTING --wait") echo jump >> "$events" ;;
  *) echo "unexpected command: $*" >&2; exit 2 ;;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	conf := subnet.Config{NodeCIDR: "172.24.7.0/24", ServiceCIDR: "172.23.0.0/24", PodCIDR: "172.24.0.0/21", MasterInterface: "eth0"}
	for _, tt := range []struct{ state, want string }{
		{"absent", "create egress service jump"},
		{"empty", "flush egress service jump"},
		{"stale", "flush egress service jump"},
		{"missing-jump", "jump"},
		{"complete", ""},
		{"legacy", "delete-jump flush-legacy delete-chain"},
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
