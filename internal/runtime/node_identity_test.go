package runtime

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestResolveWorkspaceNodeIDEnvOverride(t *testing.T) {
	t.Setenv("AGENTFLOW_NODE_ID", "custom-worker-1")
	got, err := ResolveWorkspaceNodeID(t.TempDir(), "loopforge-platform")
	if err != nil {
		t.Fatalf("valid override failed: %v", err)
	}
	if got != "custom-worker-1" {
		t.Fatalf("node id = %q, want custom-worker-1", got)
	}

	t.Setenv("AGENTFLOW_NODE_ID", "../bad id")
	if _, err := ResolveWorkspaceNodeID(t.TempDir(), "host"); err == nil {
		t.Fatal("invalid AGENTFLOW_NODE_ID accepted")
	}
}

func TestResolveWorkspaceNodeIDFreshGenericHostGetsUniqueAndPersists(t *testing.T) {
	t.Setenv("AGENTFLOW_NODE_ID", "")
	root := filepath.Join(t.TempDir(), "workspaces")
	id, err := ResolveWorkspaceNodeID(root, "loopforge-platform")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(id, "loopforge-platform-") || len(id) != len("loopforge-platform-")+8 {
		t.Fatalf("fresh generic node id = %q, want loopforge-platform-<8 hex>", id)
	}
	data, err := os.ReadFile(filepath.Join(root, ".loopforge-node-id"))
	if err != nil {
		t.Fatalf("persisted node id missing: %v", err)
	}
	if strings.TrimSpace(string(data)) != id {
		t.Fatalf("persisted id = %q, want %q", strings.TrimSpace(string(data)), id)
	}

	// A different container host after recreate reuses the persisted identity.
	reloaded, err := ResolveWorkspaceNodeID(root, "other-container-host")
	if err != nil {
		t.Fatal(err)
	}
	if reloaded != id {
		t.Fatalf("reloaded id = %q, want %q", reloaded, id)
	}
}

func TestResolveWorkspaceNodeIDExistingInstallationPreservesHost(t *testing.T) {
	t.Setenv("AGENTFLOW_NODE_ID", "")
	root := filepath.Join(t.TempDir(), "workspaces")
	if err := os.MkdirAll(filepath.Join(root, "run-1"), 0o755); err != nil {
		t.Fatal(err)
	}
	id, err := ResolveWorkspaceNodeID(root, "loopforge-platform")
	if err != nil {
		t.Fatal(err)
	}
	if id != "loopforge-platform" {
		t.Fatalf("existing install id = %q, want loopforge-platform", id)
	}
}

func TestResolveWorkspaceNodeIDConcurrentColdStart(t *testing.T) {
	t.Setenv("AGENTFLOW_NODE_ID", "")
	root := filepath.Join(t.TempDir(), "workspaces")

	const workers = 16
	ids := make([]string, workers)
	errs := make([]error, workers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			ids[idx], errs[idx] = ResolveWorkspaceNodeID(root, "loopforge-platform")
		}(i)
	}
	close(start)
	wg.Wait()

	for i := 0; i < workers; i++ {
		if errs[i] != nil {
			t.Fatalf("worker %d error: %v", i, errs[i])
		}
		if ids[i] == "" || ids[i] != ids[0] {
			t.Fatalf("worker %d id = %q, want %q", i, ids[i], ids[0])
		}
	}
	data, err := os.ReadFile(filepath.Join(root, ".loopforge-node-id"))
	if err != nil {
		t.Fatalf("read persisted node id: %v", err)
	}
	if strings.TrimSpace(string(data)) != ids[0] {
		t.Fatalf("persisted id = %q, want %q", strings.TrimSpace(string(data)), ids[0])
	}
}

func TestResolveWorkspaceNodeIDRuntimeNodeIDPrecedenceAndValidation(t *testing.T) {
	t.Setenv("AGENTFLOW_NODE_ID", "legacy-node")
	t.Setenv("AGENTFLOW_RUNTIME_NODE_ID", "runtime-node")
	got, err := ResolveWorkspaceNodeID(t.TempDir(), "loopforge-platform")
	if err != nil || got != "runtime-node" {
		t.Fatalf("AGENTFLOW_RUNTIME_NODE_ID override = (%q, %v), want runtime-node", got, err)
	}
	t.Setenv("AGENTFLOW_RUNTIME_NODE_ID", "../bad")
	if _, err := ResolveWorkspaceNodeID(t.TempDir(), "host"); err == nil {
		t.Fatal("invalid AGENTFLOW_RUNTIME_NODE_ID accepted")
	}
}

func TestControlledBaseEnvironmentScrubsNodeIDs(t *testing.T) {
	got := controlledBaseEnvironment([]string{
		"PATH=/bin",
		"AGENTFLOW_RUNTIME_NODE_ID=runtime-node",
		"AGENTFLOW_NODE_ID=legacy-node",
	})
	if len(got) != 1 || got[0] != "PATH=/bin" {
		t.Fatalf("controlledBaseEnvironment = %v, want [PATH=/bin]", got)
	}
}
