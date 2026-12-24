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

	"github.com/containernetworking/cni/pkg/utils"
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

var recordPattern = regexp.MustCompile(`^([a-z0-9-]+)_([a-z0-9.-]+)_([a-f0-9]{32})$`)

func recordID(containerID string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(containerID)))[:recordIDLen]
}

func podNameLimit(namespace string) int {
	return 255 - len(namespace) - recordIDLen - len("__.ready")
}

func recordName(namespace, pod, id string) string {
	return namespace + "_" + pod[:min(len(pod), podNameLimit(namespace))] + "_" + id
}

func validPodName(namespace, pod string) bool {
	return len(validation.IsDNS1123Label(namespace)) == 0 && len(validation.IsDNS1123Subdomain(pod)) == 0
}

// RecordName is the shared basename of the registration and acknowledgement files.
func RecordName(containerID string, e Endpoint) (string, error) {
	if utils.ValidateContainerID(containerID) != nil || e.UID == "" || !validPodName(e.Namespace, e.Name) {
		return "", fmt.Errorf("NetworkPolicy needs a container ID and valid Kubernetes Pod namespace/name/UID")
	}
	return recordName(e.Namespace, e.Name, recordID(containerID)), nil
}

func parseRecordID(name string) string {
	parts := recordPattern.FindStringSubmatch(name)
	if parts == nil || len(name+".ready") > 255 {
		return ""
	}
	pod := parts[2]
	// Truncation may leave the last DNS label incomplete.
	if len(pod) == podNameLimit(parts[1]) {
		pod = strings.TrimRight(pod, ".-")
	}
	if !validPodName(parts[1], pod) {
		return ""
	}
	return parts[3]
}

// Register waits for xnetd to install both the Pod and the host rules for this ADD.
func Register(ctx context.Context, dir, record string, e Endpoint) error {
	id := parseRecordID(record)
	if !e.valid() || id == "" || !validPodName(e.Namespace, e.Name) || record != recordName(e.Namespace, e.Name, id) {
		return fmt.Errorf("NetworkPolicy needs a valid endpoint record and an IPv4 attachment")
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
	path := filepath.Join(dir, record)
	if err := withRegistryLock(dir, func() error { return os.Rename(f.Name(), path+".json") }); err != nil {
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

// ReadRecord reads one registration only after verifying that its basename belongs to the container ID.
func ReadRecord(dir, containerID, name string) (Endpoint, error) {
	if utils.ValidateContainerID(containerID) != nil || parseRecordID(name) != recordID(containerID) {
		return Endpoint{}, fmt.Errorf("invalid NetworkPolicy record name %q", name)
	}
	path := filepath.Join(dir, name+".json")
	data, err := os.ReadFile(path)
	if err != nil {
		return Endpoint{}, fmt.Errorf("read endpoint record %s: %w", name, err)
	}
	var e Endpoint
	if err := json.Unmarshal(data, &e); err != nil {
		return Endpoint{}, fmt.Errorf("parse endpoint record %s: %w", name, err)
	}
	if !e.valid() || e.Ticket == "" || !validPodName(e.Namespace, e.Name) || name != recordName(e.Namespace, e.Name, recordID(containerID)) {
		return Endpoint{}, fmt.Errorf("invalid endpoint record %s", name)
	}
	return e, nil
}

func Forget(dir, containerID, name string) error {
	if utils.ValidateContainerID(containerID) != nil || parseRecordID(name) != recordID(containerID) {
		return fmt.Errorf("invalid NetworkPolicy record name %q", name)
	}
	path := filepath.Join(dir, name)
	err := withRegistryLock(dir, func() error {
		var err error
		for _, suffix := range []string{".json", ".ready"} {
			if removeErr := os.Remove(path + suffix); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
				err = errors.Join(err, removeErr)
			}
		}
		return err
	})
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// Serialize register, forget and ACK publication across CNI and Agent processes.
func withRegistryLock(dir string, run func() error) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	for {
		err := unix.Flock(int(f.Fd()), unix.LOCK_EX)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return fmt.Errorf("lock endpoint registry %s: %w", dir, err)
		}
		return run()
	}
}

func Read(dir string) (map[string]Endpoint, error) {
	files, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	out := make(map[string]Endpoint)
	for _, file := range files {
		name, ok := strings.CutSuffix(file.Name(), ".json")
		id := parseRecordID(name)
		if !ok || id == "" || !file.Type().IsRegular() {
			continue
		}
		base := filepath.Join(dir, name)
		path := base + ".json"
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
		if !e.valid() || e.Ticket == "" || !validPodName(e.Namespace, e.Name) || name != recordName(e.Namespace, e.Name, id) {
			return nil, fmt.Errorf("invalid endpoint record %s", path)
		}
		out[base] = e
	}
	return out, nil
}
