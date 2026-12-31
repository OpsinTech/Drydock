package runtime

import (
	"testing"
)

// TestZCodeChatCompletionsEffortWire pins the wire shape for a strict
// OpenAI-compatible gateway: only the standard `reasoning_effort` field may
// appear, because a sibling `thinking`/`reasoning` object is not part of Chat
// Completions and a vLLM-style server rejects the request outright.
func TestZCodeChatCompletionsEffortWire(t *testing.T) {
	home := t.TempDir()
	if _, _, err := ApplyAgentCLICredential(AgentCLIZCode, ProviderCredential{
		APIKey: "k", BaseURL: "https://vllm.intra/v1", Protocol: AgentCLIProtocolChat,
	}, AgentCLIOptions{Model: "glm-5.3", Effort: "max"}, HostAgentCLIHome(home), home, []string{"zcode"}); err != nil {
		t.Fatal(err)
	}
	files := zcodeKeyFiles(t, home)
	if len(files) != 1 {
		t.Fatalf("key files: %v", files)
	}
	rules := readJSONFile(t, files[0])["config"].(map[string]any)
	api := rules["providerConfigRules"].(map[string]any)["providerRules"].([]any)[0].(map[string]any)["config"].(map[string]any)["api"].(map[string]any)
	if api["type"] != "openai-chat-completions" {
		t.Fatalf("api type = %v", api["type"])
	}
	modelRule := rules["modelConfigRules"].(map[string]any)["providerModelRules"].([]any)[0].(map[string]any)
	configured := modelRule["config"].(map[string]any)["optionSpecs"].(map[string]any)["reasoningLevel"].(map[string]any)
	if got, want := configured["map"], `{"reasoning_effort":"max"}`; got != want {
		t.Fatalf("reasoning wire map = %v, want %s", got, want)
	}
}

// zcodeWireMap returns the generated reasoningLevel wire map for a protocol and
// endpoint.
func zcodeWireMap(t *testing.T, baseURL, protocol, effort string) string {
	t.Helper()
	home := t.TempDir()
	if _, _, err := ApplyAgentCLICredential(AgentCLIZCode, ProviderCredential{
		APIKey: "k", BaseURL: baseURL, Protocol: protocol,
	}, AgentCLIOptions{Model: "glm-5.3", Effort: effort}, HostAgentCLIHome(home), home, []string{"zcode"}); err != nil {
		t.Fatal(err)
	}
	files := zcodeKeyFiles(t, home)
	if len(files) != 1 {
		t.Fatalf("key files: %v", files)
	}
	rules := readJSONFile(t, files[0])["config"].(map[string]any)
	modelRule := rules["modelConfigRules"].(map[string]any)["providerModelRules"].([]any)[0].(map[string]any)
	configured := modelRule["config"].(map[string]any)["optionSpecs"].(map[string]any)["reasoningLevel"].(map[string]any)
	return configured["map"].(string)
}

// TestZCodeBigModelChatCompletionsKeepsThinking keeps BigModel's native toggle
// on its own Chat Completions gateway while the strict-gateway rule above still
// protects vLLM-style servers.
func TestZCodeBigModelChatCompletionsKeepsThinking(t *testing.T) {
	for _, baseURL := range []string{"https://open.bigmodel.cn/api/paas/v4", "https://api.z.ai/api/paas/v4"} {
		got := zcodeWireMap(t, baseURL, AgentCLIProtocolChat, "high")
		if got != `{"reasoning_effort":"high","thinking":{"type":"enabled"}}` {
			t.Fatalf("%s reasoning wire map = %s", baseURL, got)
		}
	}
	if got := zcodeWireMap(t, "https://vllm.intra/v1", AgentCLIProtocolChat, "high"); got != `{"reasoning_effort":"high"}` {
		t.Fatalf("strict gateway gained unknown siblings: %s", got)
	}
}
