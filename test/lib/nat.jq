def xnet_nat_rules:
    [.nftables[].rule? | select(.family == "ip" and .table == "xnet_nat" and .chain == "postrouting")];

def xnet_nat_ok:
    [.nftables[].chain? | select(.family == "ip" and .table == "xnet_nat")] as $chains |
    xnet_nat_rules as $rules |
    ($chains | length == 1) and
    ($chains[0] | .name == "postrouting" and .type == "nat" and .hook == "postrouting" and .prio == 110 and .policy == "accept") and
    ($rules | length == 2 and all(.[]; any(.expr[]; has("masquerade")) and any(.expr[]; has("counter"))));

def xnet_nat_packets:
    xnet_nat_rules | map(first(.expr[] | .counter.packets | numbers));
