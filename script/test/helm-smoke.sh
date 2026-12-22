#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/../.."
chart=charts/xnet
manifests=examples/k8s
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

check_manifest xnet.yaml --set-string image=192.168.20.1/library/xnet:v0.1.0 \
    --set networkPolicy.enabled=false

kubectl kustomize "$manifests/network-policy" > "$tmp/expected.yaml"
compare --set-string image=192.168.20.1/library/xnet:v0.1.0
compare --set-string image=192.168.20.1/library/xnet:v0.1.0 --set networkPolicy.enabled=true

render --set-string image=example.com/xnet:test,masterInterface=ens192 > "$tmp/manifest.yaml"
grep -qF -- '-master-interface=ens192' "$tmp/manifest.yaml"

reject() {
    if render "$@" > "$tmp/invalid.log" 2>&1; then
        printf 'Helm accepted invalid values: %s\n' "$*" >&2
        exit 1
    fi
    grep -F 'schema' "$tmp/invalid.log" >/dev/null
}

reject
reject --set-string image=example.com/xnet:test,mode=ipvlan-l3s
reject --set-string image=example.com/xnet:test,masterInterface=
reject --set-string image=example.com/xnet:test,networkPolicy.enabled=invalid
reject --set-string image=example.com/xnet:test,unknown=value
printf 'Helm rendering matches the deployment manifests.\n'
