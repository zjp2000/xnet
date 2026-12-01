package agent

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientfeatures "k8s.io/client-go/features"
	clientfeaturestesting "k8s.io/client-go/features/testing"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/zjp2000/xnet/internal/datapath"
	"github.com/zjp2000/xnet/internal/subnet"
)

func testNode(name, cidr string) *core.Node {
	return &core.Node{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: core.NodeSpec{PodCIDR: cidr}}
}

func TestNodeControllerSyncsRemoteDeletion(t *testing.T) {
	local := testNode("local", "172.24.0.0/24")
	remote := testNode("remote", "172.24.1.0/24")
	remote.Status.Addresses = []core.NodeAddress{
		{Type: core.NodeExternalIP, Address: "203.0.113.1"},
		{Type: core.NodeInternalIP, Address: "2001:db8::1"},
		{Type: core.NodeInternalIP, Address: "192.168.20.102"},
	}
	kube := fake.NewClientBuilder().WithObjects(local, remote, testNode("pending", ""), testNode("no-address", "172.24.2.0/24")).Build()
	n := &nodeNetwork{configured: true, conf: subnet.Config{NodeCIDR: local.Spec.PodCIDR}}
	n.conf.Master.Type, n.conf.Master.Mode = "ipvlan", "l3s"
	var snapshots [][]datapath.HostGWPeer
	ctx, fail := context.WithCancelCause(t.Context())
	defer fail(nil)
	c := nodeController{Reader: kube, local: local.Name, network: n, watchPeers: true, fail: fail,
		syncHostGWRoutes: func(_ subnet.Config, peers []datapath.HostGWPeer) error {
			snapshots = append(snapshots, peers)
			return nil
		},
	}
	reqs := c.requests(ctx, remote)
	if len(reqs) != 1 || reqs[0].Name == local.Name {
		t.Fatalf("remote requests: %v", reqs)
	}
	_, _ = c.Reconcile(ctx, reqs[0])
	if err := kube.Delete(ctx, remote); err != nil {
		t.Fatal(err)
	}
	_, _ = c.Reconcile(ctx, reqs[0])
	if err := context.Cause(ctx); err != nil {
		t.Fatal(err)
	}
	if len(snapshots) != 2 || len(snapshots[0]) != 1 || len(snapshots[1]) != 0 ||
		snapshots[0][0].CIDR != remote.Spec.PodCIDR || !snapshots[0][0].IP.Equal(net.ParseIP("192.168.20.102")) {
		t.Fatalf("unexpected snapshots before/after deletion: %v", snapshots)
	}
}

func TestNodeControllerStopsOnInvalidLocalState(t *testing.T) {
	for _, tc := range []struct{ name, cidr, want string }{
		{"lost CIDR", "", "lost its PodCIDR"},
		{"changed CIDR", "172.24.1.0/24", "local node PodCIDR changed"},
		{"deleted", "", `node "local" not found or deleted`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			builder := fake.NewClientBuilder()
			if tc.name != "deleted" {
				builder.WithObjects(testNode("local", tc.cidr))
			}
			ctx, fail := context.WithCancelCause(t.Context())
			defer fail(nil)
			c := nodeController{Reader: builder.Build(), local: "local", fail: fail,
				network: &nodeNetwork{configured: true, conf: subnet.Config{NodeCIDR: "172.24.0.0/24"}},
			}
			result, err := c.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: "local"}})
			if cause := context.Cause(ctx); err != nil || result != (ctrl.Result{}) || cause == nil || !strings.Contains(cause.Error(), tc.want) {
				t.Fatalf("result=%v error=%v cause=%v; want fatal %q", result, err, cause, tc.want)
			}
		})
	}
}

func TestNodeControllerPublishesOnlyAfterPolicyReady(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "cni-src"), filepath.Join(dir, "cni-dst")
	if err := os.WriteFile(src, []byte("test cni"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XNET_FILES_TO_COPY_ON_BOOT", src+":"+dst)
	local := testNode("local", "172.24.0.0/24")
	n := &nodeNetwork{configured: true, conf: subnet.Config{PodCIDR: "172.24.0.0/21", NodeCIDR: local.Spec.PodCIDR}, subnetFile: filepath.Join(dir, "subnet.json")}
	n.conf.Master.Type, n.conf.Master.Mode = "ipvlan", "l3s"
	ready := make(chan struct{})
	c := nodeController{Reader: fake.NewClientBuilder().WithObjects(local).Build(), local: local.Name, network: n, policyReady: ready,
		syncHostGWRoutes: func(subnet.Config, []datapath.HostGWPeer) error { return nil },
	}
	if err := c.reconcile(t.Context(), local.Name); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{n.subnetFile, dst} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("before policy ready: %s: expected no file, got %v", path, err)
		}
	}
	close(ready)
	if err := c.reconcile(t.Context(), local.Name); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{n.subnetFile, dst} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("after policy ready: %s: %v", path, err)
		}
	}
}

func TestRunControllersNodeListWatch(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		watchList  bool
	}{
		{"empty snapshot", `node "local" not found`, false},
		{"deleted on relist", `node "local" not found`, false},
		{"list forbidden", "list nodes: HTTP 403", false},
		{"watch-list unauthorized", "watch nodes: HTTP 401", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clientfeaturestesting.SetFeatureDuringTest(t, clientfeatures.WatchListClient, tc.watchList)
			t.Setenv("NODE_NAME", "local")
			var lists atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api":
					fmt.Fprint(w, `{"kind":"APIVersions","versions":["v1"]}`)
				case "/apis":
					fmt.Fprint(w, `{"kind":"APIGroupList","groups":[]}`)
				case "/api/v1":
					fmt.Fprint(w, `{"kind":"APIResourceList","groupVersion":"v1","resources":[{"name":"nodes","kind":"Node"}]}`)
				case "/api/v1/namespaces/kube-system/configmaps/kubeadm-config":
					fmt.Fprint(w, `{"kind":"ConfigMap","apiVersion":"v1","data":{"ClusterConfiguration":"networking: {podSubnet: 172.24.0.0/21, serviceSubnet: 172.23.0.0/24}"}}`)
				case "/api/v1/nodes":
					q := r.URL.Query()
					if got := q.Get("fieldSelector"); got != "metadata.name=local" {
						t.Errorf("Node fieldSelector = %q", got)
					}
					switch {
					case q.Get("watch") == "true":
						if tc.watchList {
							if q.Get("sendInitialEvents") != "true" {
								t.Error("expected watch-list")
							}
							http.Error(w, "unauthorized", http.StatusUnauthorized)
							return
						}
						if tc.name == "deleted on relist" && q.Get("resourceVersion") == "10" {
							fmt.Fprintln(w, `{"type":"ERROR","object":{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Expired","code":410}}`)
							return
						}
						w.(http.Flusher).Flush()
						<-r.Context().Done()
					case tc.name == "list forbidden":
						http.Error(w, "forbidden", http.StatusForbidden)
					case tc.name == "deleted on relist" && lists.Add(1) == 1:
						fmt.Fprint(w, `{"kind":"NodeList","apiVersion":"v1","metadata":{"resourceVersion":"10"},"items":[{"metadata":{"name":"local","resourceVersion":"10"}}]}`)
					case tc.name == "deleted on relist":
						fmt.Fprint(w, `{"kind":"NodeList","apiVersion":"v1","metadata":{"resourceVersion":"20"},"items":[]}`)
					default:
						fmt.Fprint(w, `{"kind":"NodeList","apiVersion":"v1","metadata":{"resourceVersion":"10"},"items":[]}`)
					}
				default:
					t.Errorf("unexpected API request %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()

			dir := t.TempDir()
			config := filepath.Join(dir, "kubeconfig")
			data := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters: [{name: test, cluster: {server: %s}}]
contexts: [{name: test, context: {cluster: test}}]
current-context: test
`, server.URL)
			if err := os.WriteFile(config, []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			err := runControllers(ctx, config, &nodeNetwork{subnetFile: filepath.Join(dir, "subnet.json")})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("runControllers error = %v, want %q", err, tc.want)
			}
			if tc.name == "deleted on relist" && lists.Load() < 2 {
				t.Fatalf("expected a relist, got %d lists", lists.Load())
			}
		})
	}
}
