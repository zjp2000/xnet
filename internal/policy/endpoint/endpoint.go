package endpoint

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/containernetworking/plugins/pkg/ns"
	"golang.org/x/sys/unix"
	"k8s.io/apimachinery/pkg/util/validation"
)

// Endpoint is written by the CNI in a root-only directory shared with xnetd.
type Endpoint struct {
	Namespace, Name, UID string
	NetNS, IfName        string
	IP                   netip.Addr
	Device, Inode        uint64
	Ticket               string
}

var ifNamePattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,15}$`)

func (e Endpoint) valid() bool {
	return e.Namespace != "" && e.Name != "" && e.UID != "" && e.IP.Is4() &&
		filepath.IsAbs(e.NetNS) && ifNamePattern.MatchString(e.IfName)
}

var ErrStaleNamespace = errors.New("endpoint netns disappeared or no longer matches")

// CheckNetNSIdentity is a cheap poll; OpenNS still validates the opened handle before use.
func (e Endpoint) CheckNetNSIdentity() error {
	var info unix.Stat_t
	err := unix.Stat(e.NetNS, &info)
	if errors.Is(err, os.ErrNotExist) || err == nil && (info.Dev != e.Device || info.Ino != e.Inode) {
		return ErrStaleNamespace
	}
	return err
}

func (e Endpoint) OpenNS() (ns.NetNS, error) {
	n, err := ns.GetNS(e.NetNS)
	if err != nil {
		var gone ns.NSPathNotExistErr
		if errors.As(err, &gone) || errors.Is(err, os.ErrNotExist) {
			return nil, ErrStaleNamespace
		}
		return nil, err
	}
	var info, host unix.Stat_t
	err = unix.Fstat(int(n.Fd()), &info)
	if err == nil {
		err = unix.Stat("/proc/thread-self/ns/net", &host)
	}
	if err == nil && (info.Dev != e.Device || info.Ino != e.Inode || info.Dev == host.Dev && info.Ino == host.Ino) {
		err = ErrStaleNamespace
	}
	if err != nil {
		_ = n.Close()
		return nil, err
	}
	return n, nil
}

const recordIDLen = 32 // hex digits of the SHA-256 used in readable names

func recordHash(containerID string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(containerID)))
}

// RecordName is the shared basename of the registration and acknowledgement files.
func RecordName(containerID string, e Endpoint) string {
	hash := recordHash(containerID)
	if len(validation.IsDNS1123Label(e.Namespace)) != 0 || len(validation.IsDNS1123Subdomain(e.Name)) != 0 {
		return hash
	}
	id := hash[:recordIDLen]
	// Leave room for both separators and the longer of the two file suffixes.
	pod := e.Name[:min(len(e.Name), 255-len(e.Namespace)-len(id)-len("__.ready"))]
	return e.Namespace + "_" + pod + "_" + id
}

// Register waits for xnetd to install both the Pod and the host rules for this ADD.
func Register(ctx context.Context, dir, containerID string, e Endpoint) error {
	if !e.valid() {
		return fmt.Errorf("NetworkPolicy needs a Kubernetes Pod namespace/name/UID and an IPv4 attachment")
	}
	var info unix.Stat_t
	if err := unix.Stat(e.NetNS, &info); err != nil {
		return err
	}
	e.Device, e.Inode = info.Dev, info.Ino
	n, err := e.OpenNS()
	if err != nil {
		return err
	}
	err = n.Do(func(ns.NetNS) error {
		// XNet supplies no IPv6 policy; also remove any automatic link-local address.
		err := os.WriteFile("/proc/sys/net/ipv6/conf/"+e.IfName+"/disable_ipv6", []byte("1"), 0)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	})
	_ = n.Close()
	if err != nil {
		return fmt.Errorf("disable IPv6 on NetworkPolicy endpoint: %w", err)
	}
	f, err := os.CreateTemp(dir, ".endpoint-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	e.Ticket = filepath.Base(f.Name())
	if err := errors.Join(json.NewEncoder(f).Encode(e), f.Close()); err != nil {
		return err
	}
	path := filepath.Join(dir, RecordName(containerID, e))
	if err := os.Rename(f.Name(), path+".json"); err != nil {
		return err
	}
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		ack, err := os.ReadFile(path + ".ready")
		if string(ack) == "ok:"+e.Ticket {
			return nil
		}
		if reason, rejected := strings.CutPrefix(string(ack), "reject:"+e.Ticket+"\n"); rejected && reason != "" {
			return errors.New(reason)
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for initial NetworkPolicy rules for %s/%s: %w", e.Namespace, e.Name, ctx.Err())
		case <-ticker.C:
		}
	}
}

func Forget(dir, containerID, name string) error {
	hash := recordHash(containerID)
	if name == "" {
		// Older CNI caches don't store the basename.
		name = hash
	}
	if !filepath.IsLocal(name) || filepath.Base(name) != name ||
		(name != hash && !strings.HasSuffix(name, "_"+hash[:recordIDLen])) {
		return fmt.Errorf("invalid NetworkPolicy record name %q", name)
	}
	path := filepath.Join(dir, name)
	var err error
	for _, suffix := range []string{".json", ".ready"} {
		if removeErr := os.Remove(path + suffix); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			err = errors.Join(err, removeErr)
		}
	}
	return err
}

func Read(dir string) (map[string]Endpoint, error) {
	files, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	out := make(map[string]Endpoint)
	for _, file := range files {
		path := filepath.Join(dir, file.Name())
		if filepath.Ext(path) != ".json" || !file.Type().IsRegular() {
			continue
		}
		data, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		var e Endpoint
		if err := json.Unmarshal(data, &e); err != nil {
			return nil, fmt.Errorf("read endpoint %s: %w", path, err)
		}
		if !e.valid() || e.Ticket == "" {
			return nil, fmt.Errorf("invalid endpoint record %s", path)
		}
		out[path[:len(path)-len(".json")]] = e
	}
	return out, nil
}
