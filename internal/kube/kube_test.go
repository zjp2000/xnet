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

func TestWatchNodeCIDRRelistsAfterClose(t *testing.T) {
	var lists atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("fieldSelector") != "metadata.name=local" {
			t.Errorf("fieldSelector = %q", q.Get("fieldSelector"))
		}
		w.Header().Set("Content-Type", "application/json")
		if q.Get("watch") != "true" {
			n := lists.Add(1)
			fmt.Fprintf(w, `{"kind":"NodeList","apiVersion":"v1","metadata":{"resourceVersion":"%d"},"items":[{"metadata":{"name":"local"},"spec":{"podCIDR":"10.0.%d.0/24"}}]}`, n*10, n*2-1)
			return
		}
		n := lists.Load()
		if got, want := q.Get("resourceVersion"), fmt.Sprint(n*10); got != want {
			t.Errorf("watch resourceVersion = %s, want %s", got, want)
		}
		fmt.Fprintln(w, `{"type":"MODIFIED","object":{"kind":"Node","apiVersion":"v1","metadata":{"name":"other"},"spec":{"podCIDR":"10.0.99.0/24"}}}`)
		fmt.Fprintf(w, `{"type":"MODIFIED","object":{"kind":"Node","apiVersion":"v1","metadata":{"name":"local"},"spec":{"podCIDR":"10.0.%d.0/24"}}}`+"\n", n*2)
	}))
	defer server.Close()
	client, err := kubernetes.NewForConfig(&rest.Config{Host: server.URL})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var got []string
	err = WatchNodeCIDR(ctx, client, "local", func(cidr string) error {
		got = append(got, cidr)
		if cidr == "10.0.4.0/24" {
			cancel()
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
