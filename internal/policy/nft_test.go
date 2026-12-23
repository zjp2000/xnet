package policy

import (
	"net/netip"
	"strings"
	"testing"
)

func TestNFTInitialScriptAndStableOutput(t *testing.T) {
	state := newNFTState()
	state.chain("entry", "input")
	state.chain("group", "")
	state.rule("entry", "ip saddr vmap @dispatch")
	state.rule("group", "counter drop")
	state.sets["dispatch"] = nftSet{kind: "map", typ: "ipv4_addr : verdict", elements: &elements{entries: map[string]string{
		"192.0.2.2": "goto group", "192.0.2.1": "return",
	}}}
	const want = `add table inet xnet_policy
delete table inet xnet_policy
add table inet xnet_policy
add chain inet xnet_policy entry { type filter hook input priority filter; policy accept; }
add chain inet xnet_policy group
add map inet xnet_policy dispatch { type ipv4_addr : verdict; }
add element inet xnet_policy dispatch { 192.0.2.1 : return, 192.0.2.2 : goto group }
add rule inet xnet_policy entry ip saddr vmap @dispatch
add rule inet xnet_policy group counter drop
`
	for range 10 {
		if got := state.script(nftState{}); got != want {
			t.Fatalf("initial script:\n%s", got)
		}
	}
	if got := state.script(state); got != "" {
		t.Fatalf("unchanged state generated script:\n%s", got)
	}
}

func TestNFTIncrementalScripts(t *testing.T) {
	state := func(hook, typ, verdict, ip, rule string) nftState {
		s := newNFTState()
		s.chain("entry", hook)
		s.chain("group", "")
		s.rule("entry", "ip saddr vmap @dispatch")
		s.rule("group", "%s", rule)
		s.sets["dispatch"] = nftSet{kind: "map", typ: "ipv4_addr : verdict", elements: &elements{entries: map[string]string{"192.0.2.1": verdict}}}
		s.sets["peers"] = nftSet{kind: "set", typ: typ, elements: &elements{entries: map[string]string{ip: ""}}}
		return s
	}
	const allow = "ip saddr @peers return"
	before := state("input", "ipv4_addr", "goto group", "192.0.2.2", allow)
	for _, tc := range []struct {
		name string
		next nftState
		want string
	}{
		{"NoChanges", state("input", "ipv4_addr", "goto group", "192.0.2.2", allow), ""},
		{"SetElementDiff", state("input", "ipv4_addr", "goto group", "192.0.2.3", allow),
			"delete element inet xnet_policy peers { 192.0.2.2 }\nadd element inet xnet_policy peers { 192.0.2.3 }\n"},
		{"VerdictReplacement", state("input", "ipv4_addr", "return", "192.0.2.2", allow),
			"delete element inet xnet_policy dispatch { 192.0.2.1 }\nadd element inet xnet_policy dispatch { 192.0.2.1 : return }\n"},
		{"ChainUpdate", state("input", "ipv4_addr", "goto group", "192.0.2.2", "ip saddr @peers tcp dport 80 return"),
			"flush chain inet xnet_policy group\nadd rule inet xnet_policy group ip saddr @peers tcp dport 80 return\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.next.script(before); got != tc.want {
				t.Fatalf("script:\n%s\nwant:\n%s", got, tc.want)
			}
		})
	}
	t.Run("ObjectRemovalOrder", func(t *testing.T) {
		next := state("input", "ipv4_addr", "return", "192.0.2.2", allow)
		delete(next.chains, "group")
		delete(next.sets, "peers")
		const want = `flush chain inet xnet_policy group
delete element inet xnet_policy dispatch { 192.0.2.1 }
add element inet xnet_policy dispatch { 192.0.2.1 : return }
delete set inet xnet_policy peers
delete chain inet xnet_policy group
`
		if got := next.script(before); got != want {
			t.Fatalf("removal script:\n%s", got)
		}
	})
	t.Run("IncompatibleObjectRebuild", func(t *testing.T) {
		nextHook := state("forward", "ipv4_addr", "goto group", "192.0.2.2", allow)
		nextType := state("input", "inet_service", "goto group", "80", "tcp dport @peers return")
		for _, next := range []nftState{nextHook, nextType} {
			if got := next.script(before); got != next.script(nftState{}) || !strings.Contains(got, "delete table inet xnet_policy") {
				t.Fatalf("expected a full rebuild:\n%s", got)
			}
		}
	})
}

func TestNFTPreviousStateImmutable(t *testing.T) {
	s := exampleSnapshot(100, 10, 10)
	p := s.pods[netip.MustParseAddr("172.24.1.3")]
	ep := endpointFor(p)
	previous := compile(s)
	host, pod := previous.hostRules(testPool), previous.podRules(testPool, ep, bindingFor(previous, ep.IP))
	hostScript, podScript := host.script(nftState{}), pod.script(nftState{})
	p.pod = p.pod.DeepCopy()
	p.pod.Labels["role"] = "other"
	s.pods[p.ip] = p
	next := compile(s)
	if next.hostRules(testPool).script(host) == "" || next.podRules(testPool, ep, bindingFor(next, ep.IP)).script(pod) == "" {
		t.Fatal("missing expected diff after target and member change")
	}
	if host.script(nftState{}) != hostScript || pod.script(nftState{}) != podScript {
		t.Fatal("subsequent compile changed a published state")
	}
}
