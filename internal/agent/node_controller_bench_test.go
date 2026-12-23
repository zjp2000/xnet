package agent

import (
	"fmt"
	"testing"

	core "k8s.io/api/core/v1"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"

	"github.com/zjp2000/xnet/internal/datapath"
	"github.com/zjp2000/xnet/internal/subnet"
)

// The datapath build and plan are measured separately in BenchmarkHostGWPlan:
// those helpers are private, so this measures NodeLister through the sync hook only.
func BenchmarkNodeRouteSnapshot(b *testing.B) {
	for _, count := range []int{100, 1000, 5000} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			index := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			conf := subnet.Config{PodCIDR: "10.0.0.0/8", NodeCIDR: "10.0.0.0/24"}
			if err := index.Add(testNode("local", conf.NodeCIDR)); err != nil {
				b.Fatal(err)
			}
			for i := 1; i <= count; i++ {
				node := testNode(fmt.Sprint(i), fmt.Sprintf("10.%d.%d.0/24", i/256, i%256))
				node.Status.Addresses = []core.NodeAddress{{Type: core.NodeInternalIP, Address: "192.0.2.1"}}
				if err := index.Add(node); err != nil {
					b.Fatal(err)
				}
			}
			c := &NodeController{local: "local", network: &NodeNetwork{conf: conf, configured: true}, lister: corelisters.NewNodeLister(index)}
			c.syncRoutes = func(_ subnet.Config, _ string, peers []datapath.HostGWPeer) error {
				if len(peers) != count {
					b.Fatalf("got %d peers, want %d", len(peers), count)
				}
				return nil
			}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				if err := c.SyncRoutes(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
