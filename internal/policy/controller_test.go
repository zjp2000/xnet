package policy

import (
	"context"
	"strings"
	"testing"

	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/zjp2000/xnet/internal/subnet"
)

func TestPolicyControllerDoesNotSignalReadyOnStartupFailure(t *testing.T) {
	ctx, fail := context.WithCancelCause(t.Context())
	defer fail(nil)
	c := policyController{fail: fail, onReady: func() { t.Error("policy must not signal readiness") }}
	if result, err := c.Reconcile(ctx, ctrl.Request{}); err != nil || result != (ctrl.Result{}) || ctx.Err() != nil {
		t.Fatalf("before activation: result=%v error=%v ctx=%v", result, err, ctx.Err())
	}
	c.config.Store(&subnet.Config{PodCIDR: "not a CIDR"})
	result, err := c.Reconcile(ctx, ctrl.Request{})
	if cause := context.Cause(ctx); err != nil || result != (ctrl.Result{}) || cause == nil || !strings.Contains(cause.Error(), "initialize NetworkPolicy") {
		t.Fatalf("after failure: result=%v error=%v cause=%v", result, err, cause)
	}
}
