"""Minimal file-backed kubeadm config, discovery and informer endpoints."""

import json, sys, time
from pathlib import Path
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import urlparse, parse_qs

def seed(work, pa, pa2, pb, late):
    nodes = [{"apiVersion": "v1", "kind": "Node", "metadata": {"name": n, "resourceVersion": "1"},
              "spec": {"podCIDR": f"172.24.{i}.0/24"},
              "status": {"addresses": [{"type": "InternalIP", "address": f"192.0.2.{101+i}"}]}}
             for i, n in enumerate(("a", "b"))]
    pods = [{"apiVersion": "v1", "kind": "Pod",
             "metadata": {"name": name, "namespace": "lab", "uid": "uid-" + name,
                          "resourceVersion": "1", "labels": {"role": role}},
             "spec": {"nodeName": node, "containers": [{"name": "app", "ports": [{"name": "web", "containerPort": 8081}],
                      "securityContext": {"capabilities": {"drop": ["ALL"]}}}]},
             "status": {"podIP": ip, "phase": "Running"}}
            for name, node, ip, role in [(pa, "a", "172.24.0.2", "client"), (pa2, "a", "172.24.0.3", "server"),
                                          (pb, "b", "172.24.1.2", "server"), (late, "a", "172.24.0.4", "late")]]
    pods.append({"apiVersion": "v1", "kind": "Pod", "metadata": {"name": pa + "-unsafe", "namespace": "lab",
                  "uid": "uid-" + pa + "-unsafe", "resourceVersion": "1"},
                 "spec": {"nodeName": "a", "containers": [{"name": "app"}]}})
    ns = {"apiVersion": "v1", "kind": "Namespace", "metadata": {"name": "lab", "resourceVersion": "1"}}
    for kind, items in [("nodes", nodes), ("pods", pods), ("namespaces", [ns]), ("policies", [])]:
        (Path(work) / (kind + ".json")).write_text(json.dumps({"rv": "1", "items": items}))
resources = {"/api/v1/nodes": ("v1", "Node", "nodes"), "/api/v1/pods": ("v1", "Pod", "pods"),
             "/api/v1/namespaces": ("v1", "Namespace", "namespaces"),
             "/apis/networking.k8s.io/v1/networkpolicies": ("networking.k8s.io/v1", "NetworkPolicy", "policies")}

def load(source):
    state = json.loads((Path(work) / (source + ".json")).read_text())
    return state["rv"], state["items"]

networking_version = {"groupVersion": "networking.k8s.io/v1", "version": "v1"}

class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        url = urlparse(self.path)
        if url.path == "/api":
            body = {"kind": "APIVersions", "versions": ["v1"]}
        elif url.path == "/apis":
            body = {"kind": "APIGroupList", "groups": [{"name": "networking.k8s.io",
                    "versions": [networking_version], "preferredVersion": networking_version}]}
        elif url.path in ("/api/v1", "/apis/networking.k8s.io/v1"):
            body = {"kind": "APIResourceList", "groupVersion": url.path.split("/", 2)[2],
                    "resources": [{"name": path.rsplit("/", 1)[1], "kind": kind,
                                   "namespaced": kind in ("Pod", "NetworkPolicy")}
                                  for path, (_, kind, _) in resources.items() if path.rsplit("/", 1)[0] == url.path]}
        elif url.path.endswith("/kubeadm-config"):
            body = {"apiVersion": "v1", "kind": "ConfigMap", "data": {"ClusterConfiguration":
                    "networking:\n  podSubnet: 172.24.0.0/21\n  serviceSubnet: 172.23.0.0/24\n"}}
        elif url.path in resources:
            api, kind, source = resources[url.path]
            rv, items = load(source)
            query = parse_qs(url.query)
            if query.get("watch") == ["true"]:
                initial = query.get("sendInitialEvents") == ["true"]
                requested = query.get("resourceVersion", [rv])[0]
                if not initial and requested not in ("", "0", rv):
                    self.send_response(410)
                    self.send_header("Content-Type", "application/json")
                    self.end_headers()
                    self.wfile.write(b'{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Expired","code":410}')
                    return
                self.send_response(200); self.send_header("Content-Type", "application/json"); self.end_headers()
                def send(event, obj):
                    self.wfile.write((json.dumps({"type": event, "object": obj}) + "\n").encode())
                    self.wfile.flush()
                if initial:
                    for obj in items:
                        send("ADDED", obj)
                    send("BOOKMARK", {"apiVersion": api, "kind": kind, "metadata": {"resourceVersion": rv,
                                       "annotations": {"k8s.io/initial-events-end": "true"}}})
                old = {(obj["metadata"].get("namespace"), obj["metadata"]["name"]): obj for obj in items}
                try:
                    while True:
                        time.sleep(0.1)
                        current, items = load(source)
                        if current == rv:
                            continue
                        new = {(obj["metadata"].get("namespace"), obj["metadata"]["name"]): obj for obj in items}
                        for name in old.keys() - new.keys():
                            obj = old[name]; obj["metadata"]["resourceVersion"] = current
                            send("DELETED", obj)
                        for name, obj in new.items():
                            if old.get(name) != obj:
                                send("MODIFIED" if name in old else "ADDED", obj)
                        rv, old = current, new
                except (BrokenPipeError, ConnectionResetError):
                    pass
                return
            body = {"apiVersion": api, "kind": kind + "List", "metadata": {"resourceVersion": rv}, "items": items}
        else:
            self.send_error(404); return
        self.send_response(200); self.send_header("Content-Type", "application/json"); self.end_headers()
        self.wfile.write(json.dumps(body).encode())

if sys.argv[1] == "--init":
    seed(*sys.argv[2:])
else:
    work = sys.argv[1]
    ThreadingHTTPServer(("192.0.2.1", 8080), Handler).serve_forever()
