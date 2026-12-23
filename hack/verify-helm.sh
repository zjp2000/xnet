#!/usr/bin/env bash
set -euo pipefail
cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.."
chart=charts/xnet
image=registry.example.com:5000/team/xnet:test
export image
helm lint "$chart" --strict --set-string image="$image"

verify() {
    local expected=$1
    shift
    helm template xnet "$chart" --namespace xnet-verify --set-string image="$image",masterInterface=ens192 "$@" |
        python3 -c '
import json, os, re, sys, yaml

policy = sys.argv[1] == "true"
rendered = sys.stdin.read()
assert not any(word in rendered for word in ("XNET_FILES_TO_COPY_ON_BOOT", "portmap", "portMappings"))
objects = {obj["kind"]: obj for obj in yaml.safe_load_all(rendered) if obj}
ns = "xnet-verify"
for kind in ("DaemonSet", "ConfigMap", "ServiceAccount"):
    assert objects[kind]["metadata"]["namespace"] == ns, kind
assert objects["ClusterRoleBinding"]["subjects"] == [{"kind": "ServiceAccount", "name": "xnet", "namespace": ns}]
rules = objects["ClusterRole"]["rules"]
assert all(set(rule["verbs"]) == ({"get"} if rule["resources"] == ["configmaps"] else {"list", "watch"}) for rule in rules)
assert next(rule for rule in rules if rule["resources"] == ["configmaps"])["resourceNames"] == ["kubeadm-config"]
assert {resource for rule in rules for resource in rule["resources"]} == (
    {"configmaps", "nodes", "pods", "namespaces", "networkpolicies"} if policy else {"configmaps", "nodes"})
template = objects["DaemonSet"]["spec"]["template"]
assert re.fullmatch(r"[0-9a-f]{64}", template["metadata"]["annotations"]["checksum/config"])
pod = template["spec"]
assert pod["hostNetwork"] and pod["serviceAccountName"] == "xnet"
container, = pod["containers"]
assert container["image"] == os.environ["image"]
assert container["args"] == ["-master-interface=ens192", "-network-policy=" + sys.argv[1]]
security = container["securityContext"]
assert not security["privileged"]
assert set(security["capabilities"]["add"]) == ({"NET_ADMIN", "NET_RAW", "SYS_ADMIN"} if policy else {"NET_ADMIN", "NET_RAW"})
assert security.get("seccompProfile") == ({"type": "RuntimeDefault"} if policy else None)
assert container["resources"]["requests"]["memory"] == ("100Mi" if policy else "50Mi")
assert container["resources"]["limits"]["memory"] == ("256Mi" if policy else "50Mi")
volumes = {v["name"]: v for v in pod["volumes"]}
mounts = {v["name"]: v for v in container["volumeMounts"]}
assert ("pod-netns" in volumes) == ("pod-netns" in mounts) == policy
if policy:
    assert mounts["pod-netns"]["readOnly"] and mounts["pod-netns"]["mountPropagation"] == "HostToContainer"
    assert mounts["pod-netns"]["mountPath"] == volumes["pod-netns"]["hostPath"]["path"] == "/run/netns"
assert mounts["run"]["mountPath"] == volumes["run"]["hostPath"]["path"] == "/run/xnet"
for name, path in (("cni-bin", "/opt/cni/bin"), ("cni-conf", "/etc/cni/net.d")):
    assert mounts[name]["mountPath"].rstrip("/") == path and not mounts[name].get("readOnly")
    host = volumes[name]["hostPath"]
    assert host["path"].rstrip("/") == path and host["type"] == "DirectoryOrCreate"
assert mounts["xnet-cfg"]["mountPath"].rstrip("/") == "/etc/xnet"
assert volumes["xnet-cfg"]["configMap"]["name"] == objects["ConfigMap"]["metadata"]["name"]
assert [e["value"] for e in container["env"] if e["name"] == "XNET_INSTALL_CNI"] == ["true"]
shell, flags, probe = container["readinessProbe"]["exec"]["command"]
assert (shell, flags) == ("/bin/sh", "-ec")
assert set(probe.splitlines()) == {
    "test -s /run/xnet/subnet.json",
    "test -x /opt/cni/bin/xnet",
    "test -x /opt/cni/bin/ipvlan",
    "test -x /opt/cni/bin/host-local",
    "test -s /etc/cni/net.d/10-xnet.conflist",
}
cni = json.loads(objects["ConfigMap"]["data"]["cni-conf.json"])
assert cni["name"] == "xnet-net"
assert cni["cniVersion"] == "1.0.0"
assert cni["plugins"] == [{"type": "xnet"}]
' "$expected"
}

verify true
verify true --set networkPolicy.enabled=true
verify false --set networkPolicy.enabled=false
# The deploy helper passes structured values on stdin.
printf '%s\n' '{"networkPolicy":{"enabled":false}}' | verify false --values -

reject() {
    local output
    if output=$(helm template xnet "$chart" "$@" 2>&1); then
        printf 'Helm 接受了非法参数：%s\n' "$*" >&2
        return 1
    fi
    grep -F 'schema' <<<"$output" >/dev/null || { printf '%s\n' "$output" >&2; return 1; }
}
reject
reject --set-string 'image=not an image'
reject --set-string 'image=registry.example.com/xnet@@bad'
reject --set-string image="$image",masterInterface=
reject --set-string image="$image",networkPolicy.enabled=invalid
reject --set-string image="$image",unknown=value
reject --set-string image="$image",networkPolicy.unknown=value
printf '通过：Helm lint、策略开关、权限、CNI 安装和参数校验\n'
