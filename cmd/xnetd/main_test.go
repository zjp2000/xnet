package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	clientfeatures "k8s.io/client-go/features"
	clientfeaturestesting "k8s.io/client-go/features/testing"

	"github.com/zjp2000/xnet/internal/agent"
)

func TestCleanupRoutesCommand(t *testing.T) {
	t.Setenv("XNET_INSTALL_CNI", "invalid so startup parsing must not run")
	for _, tc := range []struct {
		args        []string
		err         error
		code, calls int
	}{
		{nil, nil, 0, 1}, {nil, errors.New("list failed"), 1, 1},
		{[]string{"--help"}, nil, 0, 0}, {[]string{"extra"}, nil, 2, 0},
		{[]string{"--help", "extra"}, nil, 2, 0}, {[]string{"-kubeconfig-file=/tmp/unused"}, nil, 2, 0},
	} {
		calls := 0
		if got := run(slices.Concat([]string{"cleanup-routes"}, tc.args), func() error { calls++; return tc.err }); got != tc.code || calls != tc.calls {
			t.Errorf("args %v: exit %d calls %d, want %d/%d", tc.args, got, calls, tc.code, tc.calls)
		}
	}
}

func writeTestKubeconfig(t *testing.T, server string) string {
	t.Helper()
	config := filepath.Join(t.TempDir(), "kubeconfig")
	data := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters: [{name: test, cluster: {server: %s}}]
contexts: [{name: test, context: {cluster: test}}]
current-context: test
`, server)
	if err := os.WriteFile(config, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	return config
}

func TestRunDoesNotPublishAfterFailedApply(t *testing.T) {
	for _, tt := range []struct {
		name, pod, service, node, wantErr string
		keepOld                           bool
	}{
		{"missing kubeadm ConfigMap", "", "", "", "get kube-system/kubeadm-config", true},
		{"missing ServiceCIDR", "172.24.0.0/21", "", "", "needs networking.podSubnet and networking.serviceSubnet", true},
		{"invalid pod CIDR", "bad", "172.23.0.0/24", "172.24.7.0/24", "podCIDR must be", true},
		{"invalid service CIDR", "172.24.0.0/21", "::/64", "172.24.7.0/24", "serviceCIDR must be", true},
		{"invalid node CIDR", "172.24.0.0/21", "172.23.0.0/24", "172.24.8.0/24", "outside podCIDR", true},
		{"invalid master", "172.24.0.0/21", "172.23.0.0/24", "172.24.7.0/24", "cannot express master interface", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			clientfeaturestesting.SetFeatureDuringTest(t, clientfeatures.WatchListClient, false)
			t.Setenv("NODE_NAME", "")
			nodeName, err := os.Hostname()
			if err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/v1/namespaces/kube-system/configmaps/kubeadm-config":
					if tt.pod == "" {
						http.NotFound(w, r)
						return
					}
					conf := fmt.Sprintf("networking: {podSubnet: %q, serviceSubnet: %q}", tt.pod, tt.service)
					fmt.Fprintf(w, `{"kind":"ConfigMap","apiVersion":"v1","data":{"ClusterConfiguration":%q}}`, conf)
				case "/api/v1/nodes":
					if r.URL.Query().Get("watch") == "true" {
						w.(http.Flusher).Flush()
						<-r.Context().Done()
						return
					}
					fmt.Fprintf(w, `{"kind":"NodeList","apiVersion":"v1","metadata":{"resourceVersion":"1"},"items":[{"metadata":{"name":%q},"spec":{"podCIDR":%q}}]}`, nodeName, tt.node)
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()

			path := filepath.Join(t.TempDir(), "subnet.json")
			if err := os.WriteFile(path, []byte("previous subnet config"), 0600); err != nil {
				t.Fatal(err)
			}
			// Linux cannot have an interface with this name, so the test cannot mutate it.
			opts := agent.Options{Kubeconfig: writeTestKubeconfig(t, server.URL), SubnetFile: path, MasterInterface: strings.Repeat("x", 256)}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			if err := agent.Run(ctx, opts); err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("run error = %v, want %q", err, tt.wantErr)
			}
			data, err := os.ReadFile(path)
			if tt.keepOld {
				if err != nil || string(data) != "previous subnet config" {
					t.Fatalf("invalid input changed subnet file: %q, %v", data, err)
				}
			} else if !os.IsNotExist(err) {
				t.Fatalf("failed apply left a published subnet: %q, %v", data, err)
			}
		})
	}
}

func TestRunNodeListWatch(t *testing.T) {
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
					if got := q.Get("fieldSelector"); got != "" {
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

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			opts := agent.Options{Kubeconfig: writeTestKubeconfig(t, server.URL), SubnetFile: filepath.Join(t.TempDir(), "subnet.json"), MasterInterface: "eth0"}
			err := agent.Run(ctx, opts)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("run error = %v, want %q", err, tc.want)
			}
			if tc.name == "deleted on relist" && lists.Load() < 2 {
				t.Fatalf("expected a relist, got %d lists", lists.Load())
			}
		})
	}
}
