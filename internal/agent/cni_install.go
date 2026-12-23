package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"time"

	"k8s.io/klog/v2"
)

const requiredCNIVersion = "1.0.0"

var requiredCNIPlugins = [...]string{"ipvlan", "host-local"}

type CNIInstaller struct {
	xnetSource, pluginDir, binDir, configSrc, configDst string
	xnetInstalled, configInstalled                      bool
}

func (p CNIInstaller) xnetTarget() string { return filepath.Join(p.binDir, "xnet") }

func (p *CNIInstaller) Prepare(ctx context.Context) error {
	for _, name := range requiredCNIPlugins {
		if err := ensureCNIPlugin(ctx, filepath.Join(p.pluginDir, name), filepath.Join(p.binDir, name)); err != nil {
			return fmt.Errorf("ensure CNI plugin %s: %w", name, err)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := copyFileAtomic(p.xnetSource, p.xnetTarget(), 0755); err != nil {
		return fmt.Errorf("install XNet CNI binary at %s: %w", p.xnetTarget(), err)
	}
	p.xnetInstalled = true
	klog.InfoS("Installed XNet CNI binary", "path", p.xnetTarget())
	return nil
}

func (n *NodeNetwork) prepareCNI(ctx context.Context) error {
	if n.cni == nil {
		return nil
	}
	return n.cni.Prepare(ctx)
}

func (p *CNIInstaller) Publish() error {
	if err := copyFileAtomic(p.configSrc, p.configDst, 0644); err != nil {
		return fmt.Errorf("publish CNI configuration at %s: %w", p.configDst, err)
	}
	p.configInstalled = true
	klog.InfoS("Published CNI configuration", "path", p.configDst)
	return nil
}

func (p *CNIInstaller) CleanupConfig() error {
	if !p.configInstalled {
		return nil
	}
	return removePublishedFile(p.configDst, &p.configInstalled)
}

func (p *CNIInstaller) CleanupBinary() error {
	if !p.xnetInstalled {
		return nil
	}
	return removePublishedFile(p.xnetTarget(), &p.xnetInstalled)
}

func ensureCNIPlugin(ctx context.Context, src, dst string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := os.Lstat(dst); errors.Is(err, os.ErrNotExist) {
		tmp, err := prepareFile(src, dst, 0755)
		if err != nil {
			return fmt.Errorf("prepare installation at %s: %w", dst, err)
		}
		defer os.Remove(tmp)
		if err := validateCNIPlugin(ctx, tmp); err != nil {
			return fmt.Errorf("validate bundled plugin %s for %s: %w", src, dst, err)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		// Publish without replacing a plugin installed by another process in the meantime.
		if err := os.Link(tmp, dst); err == nil {
			klog.InfoS("Installed missing CNI plugin", "plugin", filepath.Base(dst), "path", dst)
			return nil
		} else if !errors.Is(err, os.ErrExist) {
			return err
		}
	} else if err != nil {
		return err
	}
	if err := validateCNIPlugin(ctx, dst); err != nil {
		return fmt.Errorf("validate CNI plugin %s: %w", dst, err)
	}
	klog.V(2).InfoS("Using existing CNI plugin", "plugin", filepath.Base(dst), "path", dst)
	return nil
}

func validateCNIPlugin(ctx context.Context, path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("not a regular file")
	}
	if info.Mode().Perm()&0111 == 0 {
		return errors.New("file is not executable")
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path)
	cmd.Env = append(os.Environ(), "CNI_COMMAND=VERSION")
	// Bound pipe draining if a plugin starts children that inherit stdout/stderr.
	cmd.WaitDelay = 100 * time.Millisecond
	out, err := cmd.Output()
	if err := ctx.Err(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("VERSION command timed out: %w", err)
		}
		return err
	}
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && len(bytes.TrimSpace(exit.Stderr)) != 0 {
			return fmt.Errorf("VERSION command failed: %w: %s", err, bytes.TrimSpace(exit.Stderr))
		}
		return fmt.Errorf("VERSION command failed: %w", err)
	}
	var response struct {
		SupportedVersions []string `json:"supportedVersions"`
	}
	if err := json.Unmarshal(out, &response); err != nil {
		return fmt.Errorf("invalid VERSION response: %w", err)
	}
	if !slices.Contains(response.SupportedVersions, requiredCNIVersion) {
		return fmt.Errorf("CNI version %s is not supported", requiredCNIVersion)
	}
	return nil
}

func copyFileAtomic(src, dst string, mode os.FileMode) error {
	tmp, err := prepareFile(src, dst, mode)
	if err != nil {
		return err
	}
	defer os.Remove(tmp)
	return os.Rename(tmp, dst)
}

// prepareFile stages a complete file next to dst without exposing a CNI config extension.
func prepareFile(src, dst string, mode os.FileMode) (string, error) {
	in, err := os.Open(src)
	if err != nil {
		return "", err
	}
	defer in.Close()
	out, err := os.CreateTemp(filepath.Dir(dst), ".xnet-install-*")
	if err != nil {
		return "", err
	}
	_, err = io.Copy(out, in)
	if err == nil {
		err = out.Chmod(mode)
	}
	if err := errors.Join(err, out.Close()); err != nil {
		_ = os.Remove(out.Name())
		return "", err
	}
	return out.Name(), nil
}
