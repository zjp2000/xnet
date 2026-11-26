package kube

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	clientfeatures "k8s.io/client-go/features"
	clientfeaturestesting "k8s.io/client-go/features/testing"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

func TestGetClusterCIDRRejectsMalformedYAML(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"kind":"ConfigMap","apiVersion":"v1","data":{"ClusterConfiguration":"networking: ["}}`)
	}))
	defer server.Close()
	client, err := kubernetes.NewForConfig(&rest.Config{Host: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := GetClusterCIDR(t.Context(), client); err == nil || !strings.Contains(err.Error(), "parse kubeadm ClusterConfiguration") {
		t.Fatalf("GetClusterCIDR error = %v, want YAML parse error", err)
	}
}

func TestWatchNodeCIDRRecovers(t *testing.T) {
	clientfeaturestesting.SetFeatureDuringTest(t, clientfeatures.WatchListClient, false)
	var lists, watches atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("fieldSelector") != "metadata.name=local" {
			t.Errorf("fieldSelector = %q", q.Get("fieldSelector"))
		}
		w.Header().Set("Content-Type", "application/json")
		if q.Get("watch") != "true" {
			n := lists.Add(1)
			if n == 2 {
				http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
				return
			}
			fmt.Fprintf(w, `{"kind":"NodeList","apiVersion":"v1","metadata":{"resourceVersion":"%[1]d"},"items":[{"metadata":{"name":"local","resourceVersion":"%[1]d"},"spec":{"podCIDR":"10.0.%[2]d.0/24"}}]}`, n*10, n)
			return
		}
		n := watches.Add(1)
		if n <= 3 {
			if got, want := q.Get("resourceVersion"), [...]string{"10", "12", "30"}[n-1]; got != want {
				t.Errorf("watch %d resourceVersion = %s, want %s", n, got, want)
			}
		}
		switch n {
		case 1: // 正常断开后从最后一个事件的版本继续。
			fmt.Fprintln(w, `{"type":"MODIFIED","object":{"kind":"Node","apiVersion":"v1","metadata":{"name":"other","resourceVersion":"11"},"spec":{"podCIDR":"10.0.99.0/24"}}}`)
			fmt.Fprintln(w, `{"type":"MODIFIED","object":{"kind":"Node","apiVersion":"v1","metadata":{"name":"local","resourceVersion":"12"},"spec":{"podCIDR":"10.0.2.0/24"}}}`)
		case 2: // 版本过期后重新 List，即使第一次 List 失败也要恢复。
			fmt.Fprintln(w, `{"type":"ERROR","object":{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Expired","code":410}}`)
		case 3:
			fmt.Fprintln(w, `{"type":"MODIFIED","object":{"kind":"Node","apiVersion":"v1","metadata":{"name":"local","resourceVersion":"31"},"spec":{"podCIDR":"10.0.4.0/24"}}}`)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}
	}))
	defer server.Close()
	client, err := kubernetes.NewForConfig(&rest.Config{Host: server.URL})
	if err != nil {
		t.Fatal(err)
	}

	ctx, timeout := context.WithTimeout(t.Context(), 10*time.Second)
	defer timeout()
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var got []string
	err = WatchNodeCIDR(ctx, client, "local", func(cidr string) error {
		got = append(got, cidr)
		if cidr == "10.0.4.0/24" {
			cancel(errors.New("shutdown signal"))
		}
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("WatchNodeCIDR error = %v, want cancellation", err)
	}
	want := []string{"10.0.1.0/24", "10.0.2.0/24", "10.0.3.0/24", "10.0.4.0/24"}
	if !slices.Equal(got, want) {
		t.Fatalf("applied CIDRs = %v, want %v", got, want)
	}
}

func TestWatchNodeCIDRStopsOnTerminalError(t *testing.T) {
	applyErr := errors.New("apply failed")
	for _, tt := range []struct {
		name      string
		want      string
		watchList bool
	}{
		{"missing", `node "local" not found`, false},
		{"watch-list missing", `node "local" not found`, true},
		{"list forbidden", `list node "local"`, false},
		{"watch unauthorized", `watch node "local"`, false},
		{"watch-list unauthorized", `watch node "local"`, true},
		{"deleted", `node "local" deleted`, true},
		{"deleted on relist", `node "local" deleted`, false},
		{"apply failed", "", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			clientfeaturestesting.SetFeatureDuringTest(t, clientfeatures.WatchListClient, tt.watchList)
			applied := make(chan struct{}, 1)
			var lists atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Query().Get("watch") != "true" {
					if tt.name == "deleted on relist" && lists.Add(1) > 1 {
						fmt.Fprint(w, `{"kind":"NodeList","apiVersion":"v1","metadata":{"resourceVersion":"20"},"items":[]}`)
						return
					}
					switch tt.name {
					case "missing":
						fmt.Fprint(w, `{"kind":"NodeList","apiVersion":"v1","metadata":{"resourceVersion":"10"},"items":[]}`)
					case "list forbidden":
						http.Error(w, "forbidden", http.StatusForbidden)
					default:
						fmt.Fprint(w, `{"kind":"NodeList","apiVersion":"v1","metadata":{"resourceVersion":"10"},"items":[{"metadata":{"name":"local","resourceVersion":"10"},"spec":{"podCIDR":"10.0.1.0/24"}}]}`)
					}
					return
				}
				if tt.name == "watch unauthorized" || tt.name == "watch-list unauthorized" {
					http.Error(w, "unauthorized", http.StatusUnauthorized)
					return
				}
				if r.URL.Query().Get("sendInitialEvents") == "true" {
					if tt.name != "watch-list missing" {
						fmt.Fprintln(w, `{"type":"ADDED","object":{"kind":"Node","apiVersion":"v1","metadata":{"name":"local","resourceVersion":"10"},"spec":{"podCIDR":"10.0.1.0/24"}}}`)
					}
					fmt.Fprintln(w, `{"type":"BOOKMARK","object":{"kind":"Node","apiVersion":"v1","metadata":{"resourceVersion":"10","annotations":{"k8s.io/initial-events-end":"true"}}}}`)
				}
				w.(http.Flusher).Flush()
				if tt.name == "deleted" || tt.name == "deleted on relist" {
					select {
					case <-applied:
						if tt.name == "deleted on relist" {
							fmt.Fprintln(w, `{"type":"ERROR","object":{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Expired","code":410}}`)
						} else {
							fmt.Fprintln(w, `{"type":"DELETED","object":{"kind":"Node","apiVersion":"v1","metadata":{"name":"local","resourceVersion":"11"}}}`)
						}
						w.(http.Flusher).Flush()
					case <-r.Context().Done():
					}
				}
				<-r.Context().Done()
			}))
			defer server.Close()
			client, err := kubernetes.NewForConfig(&rest.Config{Host: server.URL})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			err = WatchNodeCIDR(ctx, client, "local", func(string) error {
				if tt.name == "apply failed" {
					return applyErr
				}
				if tt.name == "deleted" || tt.name == "deleted on relist" {
					applied <- struct{}{}
				}
				return nil
			})
			if tt.name == "apply failed" {
				if !errors.Is(err, applyErr) {
					t.Fatalf("WatchNodeCIDR error = %v, want %v", err, applyErr)
				}
			} else if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("WatchNodeCIDR error = %v, want %q", err, tt.want)
			}
		})
	}
}
