#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/../.."
chart=charts/xnet
manifests=script/kube-deploy
tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT
printf 'resources: [manifest.yaml]\n' > "$tmp/kustomization.yaml"

render() {
    helm template xnet "$chart" --namespace kube-system "$@"
}

compare() {
    render "$@" > "$tmp/manifest.yaml"
    kubectl kustomize "$tmp" > "$tmp/rendered.yaml"
    diff -u "$tmp/expected.yaml" "$tmp/rendered.yaml"
}

helm lint "$chart" --strict --set-string image=example.com/xnet:test

check_manifest() {
    cp "$manifests/$1" "$tmp/manifest.yaml"
    kubectl kustomize "$tmp" > "$tmp/expected.yaml"
    shift
    compare "$@"
}

check_manifest xnet-ipvlan.yaml --set-string image=192.168.20.1/xnet:dev \
    --set mode=ipvlan-l2,networkPolicy.enabled=false
check_manifest xnet-macvlan.yaml --set-string image=192.168.20.1/xnet:dev \
    --set mode=macvlan-bridge,networkPolicy.enabled=false
check_manifest xnet-ipvlan-l3s.yaml --set-string image=192.168.20.1/library/xnet:v0.1.0 \
    --set networkPolicy.enabled=false

kubectl kustomize "$manifests/l3s-network-policy" --load-restrictor=LoadRestrictionsNone > "$tmp/expected.yaml"
compare --set-string image=192.168.20.1/library/xnet:v0.1.0

render --set-string image=example.com/xnet:test,masterInterface=ens192 > "$tmp/manifest.yaml"
grep -qF -- '-stick-cni-master=ens192' "$tmp/manifest.yaml"

reject() {
    if render "$@" > "$tmp/invalid.log" 2>&1; then
        printf 'Helm accepted invalid values: %s\n' "$*" >&2
        exit 1
    fi
    grep -F 'schema' "$tmp/invalid.log" >/dev/null
}

reject
reject --set-string image=example.com/xnet:test,mode=ipvlan-l3
reject --set-string image=example.com/xnet:test,mode=ipvlan-l2
printf 'Helm rendering matches the deployment manifests.\n'
