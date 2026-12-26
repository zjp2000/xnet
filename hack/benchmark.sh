#!/usr/bin/env bash
set -euo pipefail
export LC_ALL=C
die() { printf 'ERROR %s\n' "$*" >&2; exit 1; }
[[ $# == 2 ]] || die "usage: bash hack/benchmark.sh xnet|flannel|calico|cilium prepare|run|clean"
cni=$1
case "$cni" in xnet|flannel|calico|cilium) ;; *) die "invalid CNI" ;; esac
: "${CTX:?}" "${W1:?}" "${W2:?}" "${OUT:?}" "${IMAGE:?}" "${CLUSTER_UID:?}"
[[ $W1 != "$W2" && $OUT == /* ]] || die "set two distinct workers and an absolute OUT"
dir="$OUT/$cni"
k() { kubectl --context="$CTX" --request-timeout=90s "$@"; }
[[ $(k get ns kube-system -o jsonpath='{.metadata.uid}') == "$CLUSTER_UID" ]] || die "cluster mismatch"
pod() {
    local name=$1 node=$2 cmd=$3
    jq -n --arg name "$name" --arg node "$node" --arg image "$IMAGE" --argjson cmd "$cmd" '
    {apiVersion:"v1",kind:"Pod",metadata:{name:$name},spec:{
      nodeName:$node,restartPolicy:"Never",automountServiceAccountToken:false,
      securityContext:{runAsUser:1000,runAsGroup:1000,runAsNonRoot:true,
        seccompProfile:{type:"RuntimeDefault"},
        sysctls:[{name:"net.ipv4.ping_group_range",value:"1000 1000"}]},
      containers:[{name:"bench",image:$image,command:$cmd,
        securityContext:{allowPrivilegeEscalation:false,capabilities:{drop:["ALL"]}}}]
    }}' > "$dir/$name.json"
    k -n "$ns" create -f "$dir/$name.json"
}
if [[ $2 == prepare ]]; then
    mkdir -p "$OUT"
    mkdir "$dir" || die "use a fresh output directory"
    k get nodes "$W1" "$W2" -o json > "$dir/workers.json"
    jq -e '.items|length==2 and all(.[];any(.status.conditions[];.type=="Ready" and .status=="True"))' "$dir/workers.json" >/dev/null
    printf '%s\n' "$CTX" "$CLUSTER_UID" "$W1" "$W2" "$IMAGE" > "$dir/params"
    printf '{"apiVersion":"v1","kind":"Namespace","metadata":{"generateName":"xnet-bench-%s-"}}\n' "$cni" |
        k create -f - -o json > "$dir/ns.json"
fi
cmp -s "$dir/params" <(printf '%s\n' "$CTX" "$CLUSTER_UID" "$W1" "$W2" "$IMAGE") || die "params mismatch"
ns=$(jq -er '.metadata.name' "$dir/ns.json")
uid=$(jq -er '.metadata.uid' "$dir/ns.json")
[[ $ns == "xnet-bench-$cni-"* && $(k get ns "$ns" -o jsonpath='{.metadata.uid}') == "$uid" ]] || die "namespace mismatch"
if [[ $2 == clean ]]; then
    k delete ns "$ns" --timeout=120s
    exit 0
fi
client() { timeout 70s kubectl --context="$CTX" -n "$ns" exec client -- "$@"; }
state() {
    k -n "$ns" get pods -o json > "$dir/$1.json"
    jq -e --arg a "$W1" --arg b "$W2" --arg img "$IMAGE" '
     .items | length==3 and (map(.metadata.name)|sort)==["client","local","remote"] and
     (map(.status.podIP)|unique|length)==3 and
     (map(.status.containerStatuses[0].imageID)|unique|length)==1 and
     all(.[]; .spec.nodeName==(if .metadata.name=="remote" then $b else $a end) and
       (.spec.hostNetwork!=true) and (.spec.containers|length)==1 and
       .spec.containers[0].image==$img and (.status.podIP|test("^[0-9.]+$")) and
       .status.containerStatuses[0].ready and .status.containerStatuses[0].restartCount==0)
    ' "$dir/$1.json" >/dev/null || die "check pods in $ns"
    jq -S '[.items[]|[.metadata.name,.metadata.uid,.status.podIP,.status.containerStatuses[0].imageID]]|sort' "$dir/$1.json" > "$dir/$1.ids"
}
ipof() { jq -er --arg n "$1" '.items[]|select(.metadata.name==$n)|.status.podIP' "$dir/ready.json"; }
if [[ $2 == prepare ]]; then
    echo "namespace=$ns"
    pod client "$W1" '["sleep","infinity"]'
    pod local "$W1" '["iperf3","-s"]'
    pod remote "$W2" '["iperf3","-s"]'
    k -n "$ns" wait --for=condition=Ready pod --all --timeout=5m --request-timeout=6m
    state ready
    k -n "$ns" get pods -o wide
    for p in client local remote; do
        k -n "$ns" exec "$p" -- ip -o link show dev eth0 | tee "$dir/$p.link"
    done
    client iperf3 --version > "$dir/iperf-version.txt"
    client ping -V > "$dir/ping-version.txt"
    for target in local remote; do
        ip=$(ipof "$target")
        client ping -n -c 5 -i 0.2 "$ip"
        client iperf3 -c "$ip" -t 2 -J | jq -e '(.error==null) and (.end.sum_received.bits_per_second>0)' >/dev/null
    done
    exit 0
fi
[[ $2 == run ]] || die "unknown action"
state before
cmp "$dir/ready.ids" "$dir/before.ids"
raw="$dir/raw"
mkdir "$raw" || die "do not overwrite a run"
for round in 1 2 3 4 5; do
    for target in local remote; do
        ip=$(ipof "$target")
        prefix="$raw/$round-$target"
        date -u +"%FT%TZ $round $target" | tee -a "$dir/times.log"
        sleep 5
        client ping -n -q -s 56 -c 1000 -i 0.02 -w 45 "$ip" > "$prefix.ping"
        grep -Eq '^1000 packets transmitted, 1000 received, 0% packet loss' "$prefix.ping" || die "packet loss or unexpected ping output"
        avg=$(awk -F' = ' '/^rtt / {split($2,v,"/");print v[2]}' "$prefix.ping")
        [[ $avg =~ ^[0-9]+([.][0-9]+)?$ ]] || die "bad RTT"
        printf '%s\t%s\trtt\t%s\n' "$round" "$target" "$avg" >> "$dir/samples.tsv"
        for streams in 1 8; do
            file="$prefix-$streams.json"
            client iperf3 -c "$ip" -P "$streams" -O 3 -t 30 -J > "$file"
            rate=$(jq -er --argjson n "$streams" '
               select(.error==null and (.end.streams|length)==$n and
                 .start.test_start.protocol=="TCP" and .start.test_start.duration==30 and
                 .start.test_start.omit==3 and .end.sum_received.seconds>=29 and
                 .end.sum_received.bits_per_second>0) | .end.sum_received.bits_per_second/1e9
            ' "$file")
            printf '%s\t%s\tp%s\t%s\n' "$round" "$target" "$streams" "$rate" >> "$dir/samples.tsv"
            sleep 3
        done
    done
done
state after
cmp "$dir/ready.ids" "$dir/after.ids"
jq -Rn --arg c "$cni" '
  [inputs|split("\t")|{round:.[0],key:(.[1]+"_"+.[2]),value:(.[3]|tonumber)}]
  | group_by(.key)
  | if length!=6 or any(.[]; (map(.round)|sort)!=["1","2","3","4","5"]) then error("incomplete") else . end
  | map({key:.[0].key,value:(map(.value)|sort|{min:.[0],median:.[2],max:.[4]})})
  | from_entries + {cni:$c}
' < "$dir/samples.tsv" > "$dir/summary.tmp"
mv "$dir/summary.tmp" "$dir/summary.json"
jq -r '[.cni,.local_p1.median,.remote_p1.median,.local_p8.median,.remote_p8.median,.local_rtt.median,.remote_rtt.median]|@tsv' "$dir/summary.json" |
    awk -F'\t' '{printf "| %s | %.3f | %.3f | %.3f | %.3f | %.3f | %.3f |\n",$1,$2,$3,$4,$5,$6,$7}' | tee "$dir/row.md"
