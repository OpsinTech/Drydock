package gitwork

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
)

// WorkspaceCoWEnv controls copy-on-write reflink cloning of cached workspace
// templates into new workspaces. Defaults to "auto" (use CoW when the
// filesystem supports reflinks, otherwise fall back to regular copy).
const WorkspaceCoWEnv = "AGENTFLOW_WORKSPACE_COW"

type cowMode int

const (
	cowModeAuto cowMode = iota
	cowModeAlways
	cowModeOff
)

func workspaceCoWMode() cowMode {
	raw := strings.ToLower(strings.TrimSpace(os.Getenv(WorkspaceCoWEnv)))
	switch raw {
	case "", "auto":
		return cowModeAuto
	case "always", "1", "true", "on":
		return cowModeAlways
	case "0", "off", "false", "disabled":
		return cowModeOff
	default:
		return cowModeAuto
	}
}

var (
	reflinkSupportCache sync.Map // map[string]bool
	reflinkProbeMu      sync.Mutex
)

func reflinkSupportKey(srcDir, dstDir string) (string, bool) {
	srcInfo, srcErr := os.Stat(srcDir)
	dstInfo, dstErr := os.Stat(dstDir)
	if srcErr != nil || dstErr != nil {
		return srcDir + "\x00" + dstDir, false
	}
	srcStat, srcOK := srcInfo.Sys().(*syscall.Stat_t)
	dstStat, dstOK := dstInfo.Sys().(*syscall.Stat_t)
	if !srcOK || !dstOK {
		return srcDir + "\x00" + dstDir, false
	}
	return fmt.Sprintf("dev:%d:%d", srcStat.Dev, dstStat.Dev), true
}

func reflinkCopyCommand(src, dst string, requireReflink bool) *exec.Cmd {
	switch runtime.GOOS {
	case "darwin":
		return exec.Command("cp", "-c", "--", src, dst)
	case "linux":
		flag := "--reflink=auto"
		if requireReflink {
			flag = "--reflink=always"
		}
		return exec.Command("cp", flag, "--", src, dst)
	default:
		return nil
	}
}

func supportsReflink(srcDir, dstDir string) bool {
	switch runtime.GOOS {
	case "darwin", "linux":
	default:
		return false
	}
	key, useCache := reflinkSupportKey(srcDir, dstDir)
	if useCache {
		if cached, ok := reflinkSupportCache.Load(key); ok {
			return cached.(bool)
		}
	}
	reflinkProbeMu.Lock()
	defer reflinkProbeMu.Unlock()
	if useCache {
		if cached, ok := reflinkSupportCache.Load(key); ok {
			return cached.(bool)
		}
	}
	supported := probeReflink(srcDir, dstDir)
	if useCache {
		reflinkSupportCache.Store(key, supported)
	}
	return supported
}

func probeReflink(srcDir, dstDir string) bool {
	srcFile, err := os.CreateTemp(srcDir, ".cow-probe-*")
	if err != nil {
		return false
	}
	srcPath := srcFile.Name()
	defer os.Remove(srcPath)
	if _, err := srcFile.WriteString("probe"); err != nil {
		_ = srcFile.Close()
		return false
	}
	if err := srcFile.Close(); err != nil {
		return false
	}
	dstFile, err := os.CreateTemp(dstDir, ".cow-probe-dst-*")
	if err != nil {
		return false
	}
	dstPath := dstFile.Name()
	_ = dstFile.Close()
	_ = os.Remove(dstPath)
	defer os.Remove(dstPath)
	if !probeReflinkFile(srcPath, dstPath) {
		return false
	}
	return true
}

// copyDirContentsCoW copies entries from srcDir into dstDir while preserving
// dstDir itself (its inode may be bind-mounted into a sandbox). On filesystems
// that support reflinks (APFS on macOS, XFS/Btrfs on Linux), files are cloned
// copy-on-write; when requireReflink is false, platforms/filesystems without
// CoW fall back to a normal recursive copy.
func copyDirContentsCoW(ctx context.Context, srcDir, dstDir string, requireReflink bool) error {
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		return nil
	}
	paths := make([]string, 0, len(entries))
	for _, entry := range entries {
		paths = append(paths, filepath.Join(srcDir, entry.Name()))
	}
	switch runtime.GOOS {
	case "linux":
		flag := "--reflink=auto"
		if requireReflink {
			flag = "--reflink=always"
		}
		args := append([]string{"-a", flag, "--"}, paths...)
		args = append(args, dstDir+"/")
		cmd := exec.CommandContext(ctx, "cp", args...)
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("cp -a %s: %w (%s)", flag, err, strings.TrimSpace(string(out)))
		}
		return nil
	case "darwin":
		if requireReflink && !supportsReflink(srcDir, dstDir) {
			return fmt.Errorf("copy-on-write reflink is not supported between %q and %q", srcDir, dstDir)
		}
		if !requireReflink && !supportsReflink(srcDir, dstDir) {
			fallbackArgs := append([]string{"-Rp", "--"}, paths...)
			fallbackArgs = append(fallbackArgs, dstDir+"/")
			fallback := exec.CommandContext(ctx, "cp", fallbackArgs...)
			if fallbackOut, fallbackErr := fallback.CombinedOutput(); fallbackErr != nil {
				return fmt.Errorf("cp -Rp: %w (%s)", fallbackErr, strings.TrimSpace(string(fallbackOut)))
			}
			return nil
		}
		args := append([]string{"-cRp", "--"}, paths...)
		args = append(args, dstDir+"/")
		cmd := exec.CommandContext(ctx, "cp", args...)
		if out, err := cmd.CombinedOutput(); err != nil {
			if requireReflink || ctx.Err() != nil {
				return fmt.Errorf("cp -cRp: %w (%s)", err, strings.TrimSpace(string(out)))
			}
			if cleanErr := emptyDirectory(dstDir); cleanErr != nil {
				return fmt.Errorf("clean destination after failed reflink copy: %w", cleanErr)
			}
			fallbackArgs := append([]string{"-Rp", "--"}, paths...)
			fallbackArgs = append(fallbackArgs, dstDir+"/")
			fallback := exec.CommandContext(ctx, "cp", fallbackArgs...)
			if fallbackOut, fallbackErr := fallback.CombinedOutput(); fallbackErr != nil {
				return fmt.Errorf("cp -Rp: %w (%s)", fallbackErr, strings.TrimSpace(string(fallbackOut)))
			}
		}
		return nil
	default:
		return fmt.Errorf("copy-on-write directory copy is not supported on %s", runtime.GOOS)
	}
}
