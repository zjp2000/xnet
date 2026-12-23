package policy

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/containernetworking/plugins/pkg/ns"
	"k8s.io/klog/v2"
)

type appliedTable struct {
	state  nftState
	digest [sha256.Size]byte
}

func (a *appliedTable) sync(ctx context.Context, n ns.NetNS, next nftState, audit bool) error {
	// next 把期望状态和上次应用的状态 previous 的差异翻译成 nft 文本
	script := next.script(a.state)
	if script == "" && !audit {
		a.state = next
		return nil
	}
	apply := func(ns.NetNS) error {
		if a.state.chains != nil {
			digest, err := tableDigest(ctx)
			if err != nil || digest != a.digest {
				netns := "host"
				if n != nil {
					netns = n.Path()
				}
				klog.FromContext(ctx).Info("Rebuilding NetworkPolicy table after failed verification", "netns", netns, "error", err)
				script = next.script(nftState{})
			}
		}
		if script == "" {
			a.state = next
			return nil
		}
		if _, err := runNFT(ctx, script, "-f", "-"); err != nil {
			return err
		}
		// shortcut: a readback is not part of the write transaction; use a change monitor if external writers must be tracked concurrently.
		digest, err := tableDigest(ctx)
		if err != nil {
			return err
		}
		*a = appliedTable{state: next, digest: digest}
		return nil
	}
	var err error
	if n == nil {
		err = apply(nil)
	} else {
		err = n.Do(apply)
	}
	if err != nil {
		// A timed-out command may have committed before reporting failure.
		*a = appliedTable{}
	}
	return err
}

func tableDigest(ctx context.Context) ([sha256.Size]byte, error) {
	// Ignore packet/byte counts, but include rules and all set/map members.
	out, err := runNFT(ctx, "", "-s", "list", "table", tableFamily, tableName)
	return sha256.Sum256(out), err
}

func runNFT(ctx context.Context, script string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "nft", args...)
	cmd.Stdin = strings.NewReader(script)
	out, err := cmd.Output()
	if err != nil {
		if e, ok := err.(*exec.ExitError); ok {
			return nil, fmt.Errorf("nft %s on %s: %w: %s", strings.Join(args, " "), table, err, strings.TrimSpace(string(e.Stderr)))
		}
		return nil, fmt.Errorf("nft %s on %s: %w", strings.Join(args, " "), table, err)
	}
	return out, nil
}
