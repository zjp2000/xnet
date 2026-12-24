#!/usr/bin/env bash
set -euo pipefail
cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.."

scripts=(hack/*.sh test/integration/*.sh)
for script in "${scripts[@]}" test/integration/lib/*.sh test/e2e/*.sh test/e2e/lib/*.sh; do
    bash -n "$script"
done
# Check suites and libraries in the context of their entry points.
shellcheck -x -a -P SCRIPTDIR "${scripts[@]}" test/e2e/run.sh

for config in charts/xnet/values.schema.json internal/subnet/testdata/*.json; do
    jq -es 'length == 1 and (.[0] | type == "object")' "$config" >/dev/null
done
python3 - <<'PY'
from pathlib import Path
from ipaddress import IPv4Network
import yaml

kind = yaml.safe_load(Path('test/e2e/kind.yaml').read_text())
assert kind['kind'] == 'Cluster' and kind['apiVersion'] == 'kind.x-k8s.io/v1alpha4'
networking = kind['networking']
assert networking['disableDefaultCNI'] is True and networking['kubeProxyMode'] == 'nftables'
assert networking['ipFamily'] == 'ipv4'
assert not IPv4Network(networking['podSubnet']).overlaps(IPv4Network(networking['serviceSubnet']))
assert sorted(node['role'] for node in kind['nodes']) == ['control-plane', 'worker', 'worker']

for path in Path('test').rglob('*.py'):
    compile(path.read_text(), str(path), 'exec')  # no __pycache__
for directory, expected_kind in [('test/e2e/manifests', 'Pod')]:
    files = sorted(Path(directory).glob('*.yaml'))
    assert files, directory
    for path in files:
        docs = list(yaml.safe_load_all(path.read_text()))
        assert docs and all(isinstance(doc, dict) and doc.get('kind') == expected_kind and
                            doc.get('metadata', {}).get('name') and 'spec' in doc for doc in docs), path

policy_dir = Path('examples/network-policy')
workloads = policy_dir / 'workloads.yaml'
files = sorted(policy_dir.glob('*.yaml'))
assert workloads.is_file()
assert files, policy_dir
for path in files:
    expected_kind = 'Pod' if path == workloads else 'NetworkPolicy'
    docs = list(yaml.safe_load_all(path.read_text()))
    assert docs and all(isinstance(doc, dict) and doc.get('kind') == expected_kind and
                        doc.get('metadata', {}).get('name') and 'spec' in doc for doc in docs), path
PY
printf '通过：Shell、Python、JSON 和 YAML 检查\n'
