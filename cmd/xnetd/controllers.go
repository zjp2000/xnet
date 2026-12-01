package main

import (
	"context"

	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"github.com/zjp2000/xnet/internal/datapath"
	"github.com/zjp2000/xnet/internal/policy"
)

func setupControllers(mgr ctrl.Manager, nodeName string, network *nodeNetwork, fail context.CancelCauseFunc) error {
	nodes := &nodeController{
		Reader: mgr.GetCache(), local: nodeName, network: network,
		watchPeers: network.conf.IPvlanL3(), syncHostGWRoutes: datapath.SyncHostGWRoutes, fail: fail,
	}
	localEvent := event.GenericEvent{Object: &core.Node{ObjectMeta: metav1.ObjectMeta{Name: nodeName}}}
	localEvents := make(chan event.GenericEvent, 1)
	localEvents <- localEvent // Check for the local Node even if the initial List is empty.
	if network.conf.PolicyDir != "" {
		ready := make(chan struct{})
		startPolicy, err := policy.SetupWithManager(mgr, nodeName, func() {
			close(ready)
			select {
			case localEvents <- localEvent:
			default: // Already queued.
			}
		}, fail)
		if err != nil {
			return err
		}
		nodes.startPolicy, nodes.policyReady = startPolicy, ready
		// The policy caches may block startup; do not serve an old subnet meanwhile.
		if err := removeFile(network.subnetFile); err != nil {
			return err
		}
	}

	return nodes.setupWithManager(mgr, localEvents)
}
