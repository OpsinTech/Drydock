package httpapi

import (
	"os"
	"testing"

	"agentflow/internal/repo"
)

// Tests isolate assistant state by pointing AGENTFLOW_ASSISTANT_SESSION_DIR at
// a temporary directory. Conversation roots follow it only while
// AGENTFLOW_CONVERSATION_DIR is unset, so a value from the shell would send
// them to a real directory shared by every test.
func TestMain(m *testing.M) {
	os.Unsetenv("AGENTFLOW_CONVERSATION_DIR")
	cleanup := repo.UseSandboxVisibleTempDir()
	code := m.Run()
	cleanup()
	os.Exit(code)
}

// allowLoopbackEgress permits local httptest fixtures through the shared
// model-discovery and probe egress guard. Tests that verify egress blocking
// explicitly override AGENTFLOW_APPROVAL_EGRESS_ALLOW_CIDRS.
func allowLoopbackEgress(t *testing.T) {
	t.Helper()
	t.Setenv(approvalEgressAllowCIDRsEnv, "127.0.0.1/32,::1/128")
}
