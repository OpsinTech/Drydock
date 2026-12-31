package runtime

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const nodeIdentityFile = ".loopforge-node-id"

var workspaceNodeIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// ResolveWorkspaceNodeID returns a stable identity for the execution host that
// owns workspaces under workspaceRoot. Container hostnames often change across
// recreates (for example the default "loopforge-platform" Compose hostname),
// which otherwise makes fresh runs look like they live on a foreign offline
// host. The resolved identity is persisted under workspaceRoot so it survives
// restarts and container recreates.
func ResolveWorkspaceNodeID(workspaceRoot, fallbackHost string) (string, error) {
	if override := strings.TrimSpace(os.Getenv("AGENTFLOW_RUNTIME_NODE_ID")); override != "" {
		if !workspaceNodeIDPattern.MatchString(override) {
			return "", fmt.Errorf("invalid AGENTFLOW_RUNTIME_NODE_ID %q", override)
		}
		return override, nil
	}
	if override := strings.TrimSpace(os.Getenv("AGENTFLOW_NODE_ID")); override != "" {
		if !workspaceNodeIDPattern.MatchString(override) {
			return "", fmt.Errorf("invalid AGENTFLOW_NODE_ID %q", override)
		}
		return override, nil
	}
	root := strings.TrimSpace(workspaceRoot)
	if root != "" {
		idPath := filepath.Join(root, nodeIdentityFile)
		if existing, err := readPersistedNodeID(idPath); err == nil && existing != "" {
			return existing, nil
		} else if err != nil && !os.IsNotExist(err) {
			return "", err
		}
		if err := os.MkdirAll(root, 0o755); err != nil {
			return "", err
		}
	}
	existingInstallation := hasExistingWorkspaceEntries(root)
	host := strings.TrimSpace(fallbackHost)
	var id string
	switch {
	case host == "":
		id = "node-" + randomHex(4)
	case !existingInstallation && strings.EqualFold(host, "loopforge-platform"):
		id = "loopforge-platform-" + randomHex(4)
	default:
		id = sanitizeNodeID(host)
	}
	if root != "" {
		persisted, err := persistNodeIDIfAbsent(filepath.Join(root, nodeIdentityFile), id)
		if err != nil {
			return "", err
		}
		return persisted, nil
	}
	return id, nil
}

func readPersistedNodeID(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return "", fmt.Errorf("persisted node id %s must be a regular file", path)
	}
	if info.Size() > 1024 {
		return "", fmt.Errorf("persisted node id %s is too large", path)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(string(raw))
	if id == "" {
		return "", fmt.Errorf("persisted node id %s is empty", path)
	}
	if !workspaceNodeIDPattern.MatchString(id) {
		return "", fmt.Errorf("invalid persisted node id %q in %s", id, path)
	}
	return id, nil
}

func persistNodeIDIfAbsent(path, id string) (string, error) {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".loopforge-node-id.tmp-*")
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if _, err := tmp.WriteString(id + "\n"); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if err := os.Link(tmpName, path); err == nil {
		return id, nil
	}
	existing, readErr := readPersistedNodeID(path)
	if readErr == nil && existing != "" {
		return existing, nil
	}
	if readErr != nil && !os.IsNotExist(readErr) {
		return "", readErr
	}
	// Fall back to exclusive creation when hard links are unsupported.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if os.IsExist(err) {
			if existing, readErr := readPersistedNodeID(path); readErr == nil && existing != "" {
				return existing, nil
			}
			if readErr != nil {
				return "", readErr
			}
		}
		return "", err
	}
	if _, err := f.WriteString(id + "\n"); err != nil {
		_ = f.Close()
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	return id, nil
}

func hasExistingWorkspaceEntries(root string) bool {
	if root == "" {
		return false
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		return true
	}
	return false
}

func sanitizeNodeID(host string) string {
	var b strings.Builder
	for _, r := range host {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	out := b.String()
	out = strings.TrimLeft(out, "._-")
	if len(out) > 128 {
		out = out[:128]
	}
	if out == "" || !workspaceNodeIDPattern.MatchString(out) {
		return "node-" + randomHex(4)
	}
	return out
}

func randomHex(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("%08x", os.Getpid())[:n*2]
	}
	return hex.EncodeToString(buf)
}
