package sandbox

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
)

var ErrStorage = errors.New("private storage isolation unavailable or access denied")

type storageScope struct {
	runtimeHome  string
	legacyMapDir string
}

var privateHome atomic.Pointer[storageScope]

const legacyMapDirName = ".tencent-map-mcp"

// ProtectStorage pins the trusted runtime home before tool registration. A
// different home requires a separate process. Tool arguments cannot change it.
func ProtectStorage(home string) error {
	if !filepath.IsAbs(home) || filepath.Dir(filepath.Clean(home)) == filepath.Clean(home) {
		return ErrStorage
	}
	scope := storageScope{runtimeHome: filepath.Clean(home)}
	if userHome, err := os.UserHomeDir(); err == nil && filepath.IsAbs(userHome) &&
		filepath.Dir(filepath.Clean(userHome)) != filepath.Clean(userHome) {
		scope.legacyMapDir = filepath.Join(userHome, legacyMapDirName)
	}
	if !privateHome.CompareAndSwap(nil, &scope) && *privateHome.Load() != scope {
		return ErrStorage
	}
	return nil
}

func privateDirs() []string {
	home := privateHome.Load()
	if home == nil {
		return nil
	}
	dirs := []string{filepath.Join(home.runtimeHome, "runtime"), filepath.Join(home.runtimeHome, "tokens")}
	if home.legacyMapDir != "" {
		// Retained by the one-provider migration as its rollback copy.
		dirs = append(dirs, home.legacyMapDir)
	}
	return dirs
}

// CheckStorage supplements ordinary filesystem policy, including for dev.
// Callers pass both the lexical and resolved path for new leaf operations.
func CheckStorage(path string, mutation bool) error {
	if privateHome.Load() == nil {
		return nil
	}
	for _, dir := range privateDirs() {
		if pathInside(dir, path) || mutation && pathInside(path, dir) {
			return ErrStorage
		}
		if real, err := filepath.EvalSymlinks(dir); err == nil && (pathInside(real, path) || mutation && pathInside(path, real)) {
			return ErrStorage
		}
	}
	info, err := os.Stat(path)
	if err == nil && info.Mode().IsRegular() && multipleLinks(info) {
		return checkAliases()
	}
	return nil
}

// Refuse ambiguous backing files before mounting or copying any workspace.
// No file contents are read. A missing store is normal before first use.
func checkAliases() error {
	for _, dir := range privateDirs() {
		entries, err := os.ReadDir(dir)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return ErrStorage
		}
		for _, e := range entries {
			if filepath.Base(dir) == legacyMapDirName && !strings.HasPrefix(e.Name(), "key.json") {
				continue
			}
			if filepath.Base(dir) == "runtime" && !strings.HasPrefix(e.Name(), "credential") && e.Name() != "security_mode.json" {
				continue
			}
			fi, err := e.Info()
			if os.IsNotExist(err) {
				continue
			}
			if err != nil || !fi.Mode().IsRegular() || multipleLinks(fi) {
				return ErrStorage
			}
		}
	}
	return nil
}

func checkWorkspace(root string) error {
	if privateHome.Load() == nil {
		return nil
	}
	real, err := filepath.EvalSymlinks(root)
	if err != nil || CheckStorage(real, true) != nil {
		return ErrStorage
	}
	return checkAliases()
}

// HostCommand retains dev workspace and network access. The private mounts
// and PID namespace follow descendants. This is not a sandbox for unrelated
// host services or other same-user processes.
func HostCommand(ctx context.Context, argv ...string) (*exec.Cmd, error) {
	if len(argv) == 0 {
		return nil, ErrStorage
	}
	if privateHome.Load() == nil || runtime.GOOS != "linux" {
		return exec.CommandContext(ctx, argv[0], argv[1:]...), nil
	}
	const launcher = "/usr/bin/bwrap"
	if _, err := os.Stat(launcher); err != nil {
		return nil, ErrStorage
	}
	args := []string{"--die-with-parent", "--new-session", "--unshare-user", "--disable-userns", "--unshare-pid", "--cap-drop", "ALL", "--bind", "/", "/", "--proc", "/proc"}
	for _, dir := range privateDirs() {
		if dir == privateHome.Load().legacyMapDir {
			fi, err := os.Lstat(dir)
			if os.IsNotExist(err) {
				continue
			}
			if err != nil || !fi.IsDir() {
				return nil, ErrStorage
			}
		} else if err := os.MkdirAll(dir, 0700); err != nil {
			return nil, ErrStorage
		}
		real, err := filepath.EvalSymlinks(dir)
		if err != nil || real != dir {
			return nil, ErrStorage
		}
		args = append(args, "--tmpfs", dir, "--remount-ro", dir)
	}
	if checkAliases() != nil {
		return nil, ErrStorage
	}
	args = append(args, "--")
	cmd := exec.CommandContext(ctx, launcher, append(args, argv...)...)
	cmd.Env = []string{}
	for _, pair := range os.Environ() {
		k, _, _ := strings.Cut(pair, "=")
		switch k {
		case "PATH", "HOME", "USER", "LOGNAME", "SHELL", "TERM", "LANG", "TZ", "TMPDIR", "GOPATH", "GOCACHE", "GOMODCACHE", "GOROOT":
			cmd.Env = append(cmd.Env, pair)
		}
	}
	return cmd, nil
}
