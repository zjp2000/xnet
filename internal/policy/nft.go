package policy

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

const (
	tableFamily = "inet"
	tableName   = "xnet_policy"
	table       = tableFamily + " " + tableName
)

type elements struct {
	entries map[string]string // element key -> verdict (empty for a set)
}

func (e *elements) entriesOrEmpty() map[string]string {
	if e == nil {
		return nil
	}
	return e.entries
}

type nftChain struct {
	hook  string
	rules []string
}

type nftSet struct {
	kind, typ string // set or map, and its nft type
	elements  *elements
}

type nftState struct {
	chains map[string]*nftChain
	sets   map[string]nftSet
}

func newNFTState() nftState {
	return nftState{chains: make(map[string]*nftChain), sets: make(map[string]nftSet)}
}

func (s nftState) chain(name, hook string) {
	s.chains[name] = &nftChain{hook: hook}
}

func (s nftState) rule(name, format string, args ...any) {
	chain := s.chains[name]
	chain.rules = append(chain.rules, fmt.Sprintf(format, args...))
}

func (next nftState) canUpdate(previous nftState) bool {
	for name, chain := range next.chains {
		if old := previous.chains[name]; old != nil && old.hook != chain.hook {
			return false
		}
	}
	for name, set := range next.sets {
		if old, ok := previous.sets[name]; ok && (old.kind != set.kind || old.typ != set.typ) {
			return false
		}
	}
	return previous.chains != nil
}

func (next nftState) script(previous nftState) string {
	var b strings.Builder
	if !next.canUpdate(previous) {
		fmt.Fprintf(&b, "add table %[1]s\ndelete table %[1]s\nadd table %[1]s\n", table)
		previous = nftState{}
	}
	chainNames := slices.Sorted(maps.Keys(previous.chains))
	setNames := slices.Sorted(maps.Keys(previous.sets))
	var changed []string
	for _, name := range slices.Sorted(maps.Keys(next.chains)) {
		chain := next.chains[name]
		if old := previous.chains[name]; old == nil {
			fmt.Fprintf(&b, "add chain %s %s", table, name)
			if chain.hook != "" {
				fmt.Fprintf(&b, " { type filter hook %s priority filter; policy accept; }", chain.hook)
			}
			b.WriteByte('\n')
		} else if slices.Equal(chain.rules, old.rules) {
			continue
		} else {
			fmt.Fprintf(&b, "flush chain %s %s\n", table, name)
		}
		changed = append(changed, name)
	}
	// Remove references from old rules and verdict maps before deleting their targets.
	for _, name := range chainNames {
		if next.chains[name] == nil {
			fmt.Fprintf(&b, "flush chain %s %s\n", table, name)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(next.sets)) {
		set := next.sets[name]
		old, ok := previous.sets[name]
		if !ok {
			fmt.Fprintf(&b, "add %s %s %s { type %s; }\n", set.kind, table, name, set.typ)
		}
		writeElementDiff(&b, name, set.elements, old.elements)
	}
	for _, name := range setNames {
		if _, ok := next.sets[name]; !ok {
			fmt.Fprintf(&b, "delete %s %s %s\n", previous.sets[name].kind, table, name)
		}
	}
	for _, name := range chainNames {
		if next.chains[name] == nil {
			fmt.Fprintf(&b, "delete chain %s %s\n", table, name)
		}
	}
	for _, name := range changed {
		for _, rule := range next.chains[name].rules {
			fmt.Fprintf(&b, "add rule %s %s %s\n", table, name, rule)
		}
	}
	return b.String()
}

func writeElementDiff(b *strings.Builder, name string, next, previous *elements) {
	if next == previous {
		return
	}
	want, have := next.entriesOrEmpty(), previous.entriesOrEmpty()
	var remove, add []string
	for key, value := range have {
		if other, ok := want[key]; !ok || value != other {
			remove = append(remove, key)
		}
	}
	for key, value := range want {
		if other, ok := have[key]; !ok || value != other {
			if value != "" {
				key += " : " + value
			}
			add = append(add, key)
		}
	}
	writeElements(b, "delete", name, remove)
	writeElements(b, "add", name, add)
}

func writeElements(b *strings.Builder, op, name string, elements []string) {
	if len(elements) != 0 {
		slices.Sort(elements)
		fmt.Fprintf(b, "%s element %s %s { %s }\n", op, table, name, strings.Join(elements, ", "))
	}
}
