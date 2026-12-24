package agent

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

const versionStub = `#!/bin/sh
set -eu
test "$CNI_COMMAND" = VERSION
printf 'diagnostic on stderr\n' >&2
printf '%s\n' '{"cniVersion":"1.1.0","supportedVersions":["1.0.0","1.1.0"]}'
`

func testCNIPaths(t *testing.T) *CNIInstaller {
	t.Helper()
	image, bin, config := t.TempDir(), t.TempDir(), t.TempDir()
	p := &CNIInstaller{
		xnetSource: filepath.Join(image, "xnet"), pluginDir: image, binDir: bin,
		configSrc: filepath.Join(image, "cni-conf.json"), configDst: filepath.Join(config, "10-xnet.conflist"),
	}
	for _, name := range requiredCNIPlugins {
		writeTestFile(t, filepath.Join(p.pluginDir, name), versionStub, 0644)
	}
	writeTestFile(t, p.xnetSource, "image xnet", 0755)
	writeTestFile(t, p.configSrc, `{"name":"xnet-net","cniVersion":"1.0.0","plugins":[{"type":"xnet"}]}`, 0600)
	return p
}

func writeTestFile(t *testing.T, path, data string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), mode); err != nil {
		t.Fatal(err)
	}
}

func checkFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil || string(data) != content {
		t.Fatalf("%s: got %q, %v; want %q", path, data, err, content)
	}
	if got := statFile(t, path).Mode().Perm(); got != mode {
		t.Fatalf("%s: mode = %o, want %o", path, got, mode)
	}
}

func statFile(t *testing.T, path string) os.FileInfo {
	t.Helper()
	st, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func checkAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s: expected absent, got %v", path, err)
	}
}

func checkNoInstallTemps(t *testing.T, dir string) {
	t.Helper()
	if matches, err := filepath.Glob(filepath.Join(dir, ".xnet-install-*")); err != nil || len(matches) != 0 {
		t.Fatalf("temporary files in %s: %v, %v", dir, matches, err)
	}
}

func TestPrepareCNI(t *testing.T) {
	t.Setenv("CNI_COMMAND", "ADD")
	for _, tc := range []struct {
		name     string
		existing []string
	}{
		{"neither exists", nil},
		{"missing ipvlan", []string{"host-local"}},
		{"missing host-local", []string{"ipvlan"}},
		{"both compatible", []string{"ipvlan", "host-local"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := testCNIPaths(t)
			old := make(map[string]os.FileInfo)
			stub := strings.Replace(versionStub, `"cniVersion":"1.1.0","supportedVersions":["1.0.0","1.1.0"]`,
				`"cniVersion":"1.0.0","supportedVersions":["0.4.0","1.0.0"]`, 1)
			for _, name := range tc.existing {
				dst := filepath.Join(p.binDir, name)
				writeTestFile(t, dst, stub, 0700)
				old[name] = statFile(t, dst)
			}
			n := &NodeNetwork{cni: p}
			if err := n.prepareCNI(t.Context()); err != nil {
				t.Fatal(err)
			}
			for _, name := range requiredCNIPlugins {
				dst := filepath.Join(p.binDir, name)
				if old[name] != nil {
					if !os.SameFile(old[name], statFile(t, dst)) {
						t.Fatalf("replaced existing %s", name)
					}
					checkFile(t, dst, stub, 0700)
				} else {
					checkFile(t, dst, versionStub, 0755)
				}
				old[name] = statFile(t, dst)
				if err := os.Remove(filepath.Join(p.pluginDir, name)); err != nil {
					t.Fatal(err)
				}
			}
			if err := n.prepareCNI(t.Context()); err != nil {
				t.Fatal(err)
			}
			for name, info := range old {
				if !os.SameFile(info, statFile(t, filepath.Join(p.binDir, name))) {
					t.Fatalf("replaced %s on second install", name)
				}
			}
			checkFile(t, p.xnetTarget(), "image xnet", 0755)
			checkNoInstallTemps(t, p.binDir)
		})
	}
}

func TestEnsureCNIPluginRejectsInvalidFiles(t *testing.T) {
	for _, tc := range []struct {
		name, body, want string
		mode             os.FileMode
		missing          bool
	}{
		{"not executable", "exit 0", "not executable", 0644, false},
		{"unsupported", `echo '{"supportedVersions":["1.1.0"]}'`, "CNI version 1.0.0 is not supported", 0755, false},
		{"malformed JSON", "echo invalid", "invalid VERSION response", 0755, false},
		{"command failed", "echo diagnostic >&2; exit 2", "exit status 2: diagnostic", 0755, false},
		{"command timed out", "exec sleep 60", "VERSION command timed out", 0755, false},
		{"directory", "", "not a regular file", os.ModeDir, false},
		{"dangling symlink", "", "not a regular file", os.ModeSymlink, false},
		{"missing source", "", "no such file", 0, true},
		{"invalid bundled plugin", "echo invalid", "invalid VERSION response", 0644, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dst, src := filepath.Join(t.TempDir(), "ipvlan"), filepath.Join(t.TempDir(), "ipvlan")
			script := "#!/bin/sh\n" + tc.body + "\n"
			var before os.FileInfo
			switch {
			case tc.missing:
				if tc.mode != 0 {
					writeTestFile(t, src, script, tc.mode)
				}
			case tc.mode == os.ModeDir:
				if err := os.Mkdir(dst, 0755); err != nil {
					t.Fatal(err)
				}
			case tc.mode == os.ModeSymlink:
				if err := os.Symlink(src, dst); err != nil {
					t.Fatal(err)
				}
			default:
				writeTestFile(t, dst, script, tc.mode)
			}
			if !tc.missing {
				before = statFile(t, dst)
				writeTestFile(t, src, versionStub, 0755)
			}
			if err := ensureCNIPlugin(t.Context(), src, dst); err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), dst) {
				t.Fatalf("ensure plugin = %v, want %q and target path", err, tc.want)
			}
			if tc.missing {
				checkAbsent(t, dst)
			} else if !os.SameFile(before, statFile(t, dst)) {
				t.Fatal("changed an existing plugin")
			}
			if tc.mode.IsRegular() && !tc.missing {
				checkFile(t, dst, script, tc.mode)
			}
			checkNoInstallTemps(t, filepath.Dir(dst))
		})
	}
}

func TestEnsureCNIPluginCanceled(t *testing.T) {
	p := testCNIPaths(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	dst := filepath.Join(p.binDir, "ipvlan")
	if err := ensureCNIPlugin(ctx, filepath.Join(p.pluginDir, "ipvlan"), dst); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}
	checkAbsent(t, dst)
	checkNoInstallTemps(t, p.binDir)
}

func TestEnsureCNIPluginKeepsConcurrentWinner(t *testing.T) {
	for _, compatible := range []bool{true, false} {
		name := "incompatible"
		winner := "#!/bin/sh\nexit 5\n"
		if compatible {
			name = "compatible"
			winner = versionStub + "# other installer\n"
		}
		t.Run(name, func(t *testing.T) {
			p := testCNIPaths(t)
			src, dst := filepath.Join(p.pluginDir, "ipvlan"), filepath.Join(p.binDir, "ipvlan")
			t.Setenv("TEST_PLUGIN_TARGET", dst)
			t.Setenv("TEST_PLUGIN_WINNER", filepath.Join(p.pluginDir, "winner"))
			writeTestFile(t, filepath.Join(p.pluginDir, "winner"), winner, 0755)
			// Simulate the other installer winning after the initial check but before publication.
			writeTestFile(t, src, versionStub+`cp -p "$TEST_PLUGIN_WINNER" "$TEST_PLUGIN_TARGET"`+"\n", 0644)
			if err := ensureCNIPlugin(t.Context(), src, dst); (err == nil) != compatible {
				t.Fatalf("ensure plugin = %v, compatible winner = %t", err, compatible)
			}
			checkFile(t, dst, winner, 0755)
			checkNoInstallTemps(t, p.binDir)
		})
	}
}

func TestCopyFileAtomic(t *testing.T) {
	p := testCNIPaths(t)
	dst := p.xnetTarget()
	if err := copyFileAtomic(p.xnetSource, dst, 0755); err != nil {
		t.Fatal(err)
	}
	checkFile(t, dst, "image xnet", 0755)
	old, err := os.Open(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	for _, source := range []string{p.binDir, filepath.Join(p.pluginDir, "missing")} {
		if err := copyFileAtomic(source, dst, 0755); err == nil {
			t.Fatalf("copied invalid source %s", source)
		}
		checkFile(t, dst, "image xnet", 0755)
	}
	writeTestFile(t, p.xnetSource, "new xnet", 0755)
	if err := copyFileAtomic(p.xnetSource, dst, 0755); err != nil {
		t.Fatal(err)
	}
	// An open reader must still see the old contents after replacement.
	if data, err := io.ReadAll(old); err != nil || string(data) != "image xnet" {
		t.Fatalf("old reader = %q, %v", data, err)
	}
	checkFile(t, dst, "new xnet", 0755)
	if err := copyFileAtomic(p.configSrc, p.configDst, 0644); err != nil {
		t.Fatal(err)
	}
	if got := statFile(t, p.configDst).Mode().Perm(); got != 0644 {
		t.Fatalf("config mode = %o", got)
	}
	checkNoInstallTemps(t, p.binDir)
	checkNoInstallTemps(t, filepath.Dir(p.configDst))
}

func TestCopyFileAtomicWriteFailure(t *testing.T) {
	const childDir = "XNET_TEST_INSTALL_WRITE_FAILURE_DIR"
	if dir := os.Getenv(childDir); dir != "" {
		// Limit only the subprocess so a real write failure does not affect other tests.
		signal.Ignore(unix.SIGXFSZ)
		if err := unix.Setrlimit(unix.RLIMIT_FSIZE, &unix.Rlimit{Cur: 1024, Max: 1024}); err != nil {
			t.Fatal(err)
		}
		err := copyFileAtomic(filepath.Join(dir, "src"), filepath.Join(dir, "dst"), 0644)
		if !errors.Is(err, unix.EFBIG) {
			t.Fatalf("expected a failed write, got %v", err)
		}
		return
	}
	dir := t.TempDir()
	dst := filepath.Join(dir, "dst")
	writeTestFile(t, dst, "old file", 0644)
	writeTestFile(t, filepath.Join(dir, "src"), strings.Repeat("x", 2048), 0644)
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestCopyFileAtomicWriteFailure$")
	cmd.Env = append(os.Environ(), childDir+"="+dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("child: %v\n%s", err, out)
	}
	checkFile(t, dst, "old file", 0644)
	checkNoInstallTemps(t, dir)
}

func TestCNIStartupFailureKeepsOldConfig(t *testing.T) {
	for _, failure := range []string{"standard plugin", "xnet binary", "node initialization"} {
		t.Run(failure, func(t *testing.T) {
			p := testCNIPaths(t)
			hostLocal := filepath.Join(p.binDir, "host-local")
			writeTestFile(t, hostLocal, versionStub, 0755)
			writeTestFile(t, p.xnetTarget(), "old xnet", 0755)
			writeTestFile(t, p.configDst, "old config", 0644)
			want := "failed to initialize node"
			switch failure {
			case "standard plugin":
				writeTestFile(t, hostLocal, "invalid executable", 0755)
				want = "validate CNI plugin"
			case "xnet binary":
				if err := os.Remove(p.xnetSource); err != nil {
					t.Fatal(err)
				}
				want = "install XNet CNI binary"
			}
			n := &NodeNetwork{cni: p, subnetFile: filepath.Join(t.TempDir(), "subnet.json")}
			var err error
			if failure == "node initialization" {
				err = n.prepareCNI(t.Context())
				if err == nil {
					err = errors.New("failed to initialize node")
				}
			} else {
				err = n.prepareCNI(t.Context())
			}
			if err == nil || !strings.Contains(err.Error(), want) || n.subnetPublished || n.cni.configInstalled {
				t.Fatalf("startup: published = %t, error = %v; want %q", n.subnetPublished || n.cni.configInstalled, err, want)
			}
			if err := n.Cleanup(); err != nil {
				t.Fatal(err)
			}
			checkAbsent(t, n.subnetFile)
			checkFile(t, p.configDst, "old config", 0644)
			if failure == "node initialization" {
				checkAbsent(t, p.xnetTarget())
			} else {
				checkFile(t, p.xnetTarget(), "old xnet", 0755)
			}
			checkFile(t, filepath.Join(p.binDir, "ipvlan"), versionStub, 0755)
			_ = statFile(t, hostLocal)
		})
	}
}

func TestCNIPublicationAndCleanup(t *testing.T) {
	for _, tc := range []struct{ name, wantErr string }{
		{"disabled", ""}, {"subnet write failed", "publish subnet file"},
		{"config write failed", "publish CNI configuration"}, {"success", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := testCNIPaths(t)
			n := &NodeNetwork{cni: p, subnetFile: filepath.Join(t.TempDir(), "subnet.json")}
			writeTestFile(t, p.configDst, "old config", 0644)
			other := filepath.Join(p.binDir, "other-plugin")
			writeTestFile(t, other, "unmanaged", 0755)
			switch tc.name {
			case "disabled":
				n.cni = nil
				writeTestFile(t, p.xnetTarget(), "unmanaged xnet", 0755)
			case "subnet write failed":
				if err := os.Mkdir(n.subnetFile, 0755); err != nil {
					t.Fatal(err)
				}
			case "config write failed":
				if err := os.Remove(p.configSrc); err != nil {
					t.Fatal(err)
				}
			}
			if err := n.prepareCNI(t.Context()); err != nil {
				t.Fatal(err)
			}
			err := n.publish()
			success := tc.wantErr == ""
			published := n.subnetPublished && (n.cni == nil || n.cni.configInstalled)
			if (err == nil) != success || (!success && !strings.Contains(err.Error(), tc.wantErr)) || published != success {
				t.Fatalf("publish: published = %t, error = %v; want %q", published, err, tc.wantErr)
			}
			if tc.name == "config write failed" {
				if !n.subnetPublished {
					t.Fatal("subnet ownership was lost after conflist publication failed")
				}
				_ = statFile(t, n.subnetFile)
			}
			if success {
				_ = statFile(t, n.subnetFile)
			}
			if tc.name == "success" {
				checkFile(t, p.configDst, `{"name":"xnet-net","cniVersion":"1.0.0","plugins":[{"type":"xnet"}]}`, 0644)
				checkFile(t, p.xnetTarget(), "image xnet", 0755)
			}
			for range 2 {
				if err := n.Cleanup(); err != nil {
					t.Fatal(err)
				}
			}
			if tc.name != "subnet write failed" {
				checkAbsent(t, n.subnetFile)
			}
			if tc.name == "success" {
				checkAbsent(t, p.configDst)
			} else {
				checkFile(t, p.configDst, "old config", 0644)
			}
			for _, name := range requiredCNIPlugins {
				path := filepath.Join(p.binDir, name)
				if n.cni == nil {
					checkAbsent(t, path)
				} else {
					checkFile(t, path, versionStub, 0755)
				}
			}
			if n.cni == nil {
				checkFile(t, p.xnetTarget(), "unmanaged xnet", 0755)
			} else {
				checkAbsent(t, p.xnetTarget())
			}
			checkFile(t, other, "unmanaged", 0755)
			checkNoInstallTemps(t, p.binDir)
			checkNoInstallTemps(t, filepath.Dir(p.configDst))
		})
	}
}
