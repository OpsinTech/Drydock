package runtime

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentflow/internal/domain"
)

// openCodeLimits writes an OpenCode config and returns the limit object of the
// generated model entry, plus whether it exists at all.
func openCodeLimits(t *testing.T, credential ProviderCredential, model string) (map[string]any, bool) {
	t.Helper()
	home := t.TempDir()
	_, env, err := ApplyAgentCLICredential(AgentCLIOpenCode, credential, AgentCLIOptions{Model: model}, HostAgentCLIHome(home), home, []string{"opencode", "run", "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	var config struct {
		Provider map[string]struct {
			Models map[string]map[string]any `json:"models"`
		} `json:"provider"`
	}
	if err := json.Unmarshal([]byte(env["OPENCODE_CONFIG_CONTENT"]), &config); err != nil {
		t.Fatal(err)
	}
	limit, ok := config.Provider["agentflow"].Models[model]["limit"].(map[string]any)
	return limit, ok
}

// TestOpenCodeConfiguredModelLimits pins the user's saved limits for a
// self-hosted gateway: OpenCode expects both a context and an output value, and
// the configured numbers must beat any built-in fallback.
func TestOpenCodeConfiguredModelLimits(t *testing.T) {
	const model = "qwen3-coder"
	credential := func(models ...domain.CLIModel) ProviderCredential {
		return ProviderCredential{APIKey: "k", BaseURL: "https://vllm.intra/v1", Protocol: AgentCLIProtocolChat, Models: models}
	}
	t.Run("both limits configured", func(t *testing.T) {
		limit, ok := openCodeLimits(t, credential(domain.CLIModel{ID: model, ContextWindow: 32768, MaxOutputTokens: 4096}), model)
		if !ok || limit["context"] != float64(32768) || limit["output"] != float64(4096) {
			t.Fatalf("limit = %v (present %v)", limit, ok)
		}
	})
	t.Run("output only falls back to a conservative context", func(t *testing.T) {
		limit, ok := openCodeLimits(t, credential(domain.CLIModel{ID: model, MaxOutputTokens: 2048}), model)
		if !ok || limit["output"] != float64(2048) || limit["context"] != float64(defaultOutputContextFloor) {
			t.Fatalf("limit = %v (present %v)", limit, ok)
		}
	})
	t.Run("configured output wins over the zhipu fallback", func(t *testing.T) {
		limit, ok := openCodeLimits(t, ProviderCredential{
			APIKey: "k", BaseURL: "https://open.bigmodel.cn/api/paas/v4", Protocol: AgentCLIProtocolChat,
			Models: []domain.CLIModel{{ID: "glm-4.5-flash", MaxOutputTokens: 4096}},
		}, "glm-4.5-flash")
		if !ok || limit["output"] != float64(4096) || limit["context"] != float64(zhipuFlashContext) {
			t.Fatalf("limit = %v (present %v)", limit, ok)
		}
	})
	t.Run("context only keeps the CLI output default", func(t *testing.T) {
		limit, ok := openCodeLimits(t, credential(domain.CLIModel{ID: model, ContextWindow: 131072}), model)
		if !ok || limit["context"] != float64(131072) || limit["output"] != float64(defaultOpenCodeOutputLimit) {
			t.Fatalf("limit = %v (present %v)", limit, ok)
		}
	})
	t.Run("output is clamped to a smaller configured context", func(t *testing.T) {
		limit, ok := openCodeLimits(t, credential(domain.CLIModel{ID: model, ContextWindow: 16384}), model)
		if !ok || limit["context"] != float64(16384) || limit["output"] != float64(16384) {
			t.Fatalf("limit = %v (present %v)", limit, ok)
		}
	})
	t.Run("zhipu fallback fills the output when only the context is configured", func(t *testing.T) {
		limit, ok := openCodeLimits(t, ProviderCredential{
			APIKey: "k", BaseURL: "https://open.bigmodel.cn/api/paas/v4", Protocol: AgentCLIProtocolChat,
			Models: []domain.CLIModel{{ID: "glm-4.5-flash", ContextWindow: zhipuFlashContext}},
		}, "glm-4.5-flash")
		if !ok || limit["output"] != float64(98304) || limit["context"] != float64(zhipuFlashContext) {
			t.Fatalf("limit = %v (present %v)", limit, ok)
		}
	})
	t.Run("nothing configured keeps the CLI default", func(t *testing.T) {
		if limit, ok := openCodeLimits(t, credential(domain.CLIModel{ID: model}), model); ok {
			t.Fatalf("unconfigured model gained a limit: %v", limit)
		}
	})
}

// kimiConfig reads the generated Kimi config.toml.
func kimiConfig(t *testing.T, credential ProviderCredential, model string, options AgentCLIOptions) (string, map[string]string) {
	t.Helper()
	home := t.TempDir()
	_, env, err := ApplyAgentCLICredential(AgentCLIKimi, credential, options, HostAgentCLIHome(home), home, []string{"kimi", model})
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(home, ".kimi-code", "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data), env
}

// TestKimiConfiguredContextWindow keeps the CLI from filling a context the
// gateway does not actually have.
func TestKimiConfiguredContextWindow(t *testing.T) {
	const model = "kimi-k2"
	config, _ := kimiConfig(t, ProviderCredential{
		APIKey: "k", BaseURL: "https://vllm.intra/v1", Protocol: AgentCLIProtocolChat,
		Models: []domain.CLIModel{{ID: model, ContextWindow: 131072}},
	}, model, AgentCLIOptions{Model: model})
	if !strings.Contains(config, "max_context_size = 131072") {
		t.Fatalf("configured context window was ignored:\n%s", config)
	}
	config, _ = kimiConfig(t, ProviderCredential{
		APIKey: "k", BaseURL: "https://vllm.intra/v1", Protocol: AgentCLIProtocolChat,
	}, model, AgentCLIOptions{Model: model})
	if !strings.Contains(config, "max_context_size = 262144") {
		t.Fatalf("unconfigured model lost the native default:\n%s", config)
	}
}

// TestKimiConfiguredOutputLimit covers max_output_size: it is emitted only when
// the user saved a cap (so existing configs stay byte-identical), and it can
// never exceed the declared window.
func TestKimiConfiguredOutputLimit(t *testing.T) {
	const model = "kimi-k2"
	kimi := func(models ...domain.CLIModel) string {
		config, _ := kimiConfig(t, ProviderCredential{
			APIKey: "k", BaseURL: "https://vllm.intra/v1", Protocol: AgentCLIProtocolChat, Models: models,
		}, model, AgentCLIOptions{Model: model})
		return config
	}
	t.Run("both limits configured", func(t *testing.T) {
		config := kimi(domain.CLIModel{ID: model, ContextWindow: 131072, MaxOutputTokens: 8192})
		if !strings.Contains(config, "max_context_size = 131072") || !strings.Contains(config, "max_output_size = 8192") {
			t.Fatalf("configured limits were ignored:\n%s", config)
		}
	})
	t.Run("unset output omits the key", func(t *testing.T) {
		if config := kimi(domain.CLIModel{ID: model, ContextWindow: 131072}); strings.Contains(config, "max_output_size") {
			t.Fatalf("an invented output limit:\n%s", config)
		}
	})
	t.Run("output is clamped to a smaller context", func(t *testing.T) {
		config := kimi(domain.CLIModel{ID: model, ContextWindow: 8192, MaxOutputTokens: 16384})
		if !strings.Contains(config, "max_context_size = 8192") || !strings.Contains(config, "max_output_size = 8192") {
			t.Fatalf("output was not clamped:\n%s", config)
		}
	})
	t.Run("output alone widens the window", func(t *testing.T) {
		config := kimi(domain.CLIModel{ID: model, MaxOutputTokens: 327680})
		if !strings.Contains(config, "max_context_size = 327680") || !strings.Contains(config, "max_output_size = 327680") {
			t.Fatalf("an output larger than the default window was kept:\n%s", config)
		}
	})
}

// TestKimiCustomGatewayIgnoresEffort records the degraded-but-working choice: a
// third-party gateway owns its thinking defaults, so a per-turn effort is not
// forced on it, but an illegal value is still rejected.
func TestKimiCustomGatewayIgnoresEffort(t *testing.T) {
	const model = "kimi-k2"
	_, env := kimiConfig(t, ProviderCredential{
		APIKey: "k", BaseURL: "https://vllm.intra/v1", Protocol: AgentCLIProtocolChat,
	}, model, AgentCLIOptions{Model: model, Effort: "high"})
	if got := env[kimiThinkingEffortEnv]; got != "" {
		t.Fatalf("custom gateway received a native effort override %q", got)
	}
	home := t.TempDir()
	if _, _, err := ApplyAgentCLICredential(AgentCLIKimi, ProviderCredential{
		APIKey: "k", BaseURL: "https://vllm.intra/v1", Protocol: AgentCLIProtocolChat,
	}, AgentCLIOptions{Model: model, Effort: "bogus"}, HostAgentCLIHome(home), home, nil); err == nil {
		t.Fatal("an illegal effort level was accepted")
	}
}

// piModelConfig reads the single generated Pi model entry.
func piModelConfig(t *testing.T, credential ProviderCredential, model string, options AgentCLIOptions) map[string]any {
	t.Helper()
	home := t.TempDir()
	if _, _, err := ApplyAgentCLICredential(AgentCLIPi, credential, options, HostAgentCLIHome(home), home, []string{"pi"}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(home, ".pi", "agent", "models.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Providers map[string]struct {
			Models []map[string]any `json:"models"`
		} `json:"providers"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	models := doc.Providers["agentflow"].Models
	if len(models) != 1 {
		t.Fatalf("got %d model entries, want 1", len(models))
	}
	return models[0]
}

// TestPiConfigurationFollowsSavedCatalog covers both regressions a plain
// gateway hits: an unnecessary reasoning flag and unknown limits.
func TestPiConfigurationFollowsSavedCatalog(t *testing.T) {
	const model = "qwen3-coder"
	base := ProviderCredential{APIKey: "k", BaseURL: "https://vllm.intra/v1", Protocol: AgentCLIProtocolChat}
	with := func(update func(*domain.CLIModel)) ProviderCredential {
		credential := ProviderCredential{APIKey: base.APIKey, BaseURL: base.BaseURL, Protocol: base.Protocol}
		entry := domain.CLIModel{ID: model}
		update(&entry)
		credential.Models = []domain.CLIModel{entry}
		return credential
	}

	t.Run("plain chat model announces no reasoning", func(t *testing.T) {
		config := piModelConfig(t, base, model, AgentCLIOptions{Model: model})
		if _, ok := config["reasoning"]; ok {
			t.Fatalf("reasoning was announced for a plain model: %v", config)
		}
	})
	t.Run("configured efforts imply reasoning", func(t *testing.T) {
		levels := []string{"low", "high"}
		config := piModelConfig(t, with(func(m *domain.CLIModel) { m.ReasoningEfforts = &levels }), model, AgentCLIOptions{Model: model})
		if config["reasoning"] != true {
			t.Fatalf("declared reasoning efforts were ignored: %v", config)
		}
	})
	t.Run("discovered efforts imply reasoning", func(t *testing.T) {
		levels := []string{"high"}
		config := piModelConfig(t, with(func(m *domain.CLIModel) { m.DiscoveredReasoningEfforts = &levels }), model, AgentCLIOptions{Model: model})
		if config["reasoning"] != true {
			t.Fatalf("discovered reasoning efforts were ignored: %v", config)
		}
	})
	t.Run("an explicit effort implies reasoning", func(t *testing.T) {
		config := piModelConfig(t, base, model, AgentCLIOptions{Model: model, Effort: "high"})
		if config["reasoning"] != true {
			t.Fatalf("explicit effort was ignored: %v", config)
		}
	})
	t.Run("configured limits are written", func(t *testing.T) {
		config := piModelConfig(t, with(func(m *domain.CLIModel) { m.ContextWindow, m.MaxOutputTokens = 65536, 8192 }), model, AgentCLIOptions{Model: model})
		if config["contextWindow"] != float64(65536) || config["maxTokens"] != float64(8192) {
			t.Fatalf("limits = %v", config)
		}
	})
	t.Run("nothing configured omits both limits", func(t *testing.T) {
		config := piModelConfig(t, base, model, AgentCLIOptions{Model: model})
		if _, ok := config["contextWindow"]; ok {
			t.Fatalf("an invented context window: %v", config)
		}
		if _, ok := config["maxTokens"]; ok {
			t.Fatalf("an invented output limit: %v", config)
		}
	})
}

// dshModelConfig reads the gateway model entry from the DeepSeek Harness patch.
func dshModelConfig(t *testing.T, credential ProviderCredential, model string) map[string]json.RawMessage {
	t.Helper()
	home := t.TempDir()
	if _, _, err := ApplyAgentCLICredential(AgentCLIDeepSeek, credential, AgentCLIOptions{Model: model}, HostAgentCLIHome(home), "/home",
		[]string{"dsh", "--profile", "headless", "--json", "fixture"}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(home, ".dsh", "agentflow-model.json"))
	if err != nil {
		t.Fatal(err)
	}
	var patch []struct {
		Config struct {
			Providers map[string]struct{ Models []map[string]json.RawMessage }
		}
	}
	if err := json.Unmarshal(data, &patch); err != nil {
		t.Fatal(err)
	}
	for _, module := range patch {
		if provider, ok := module.Config.Providers["agentflow"]; ok && len(provider.Models) == 1 {
			return provider.Models[0]
		}
	}
	t.Fatal("no configured gateway model")
	return nil
}

// TestDeepSeekHarnessConfiguredModelLimits mirrors the OpenCode expectation:
// saved values win, an unset one keeps the endpoint-specific fallback.
func TestDeepSeekHarnessConfiguredModelLimits(t *testing.T) {
	const model = "qwen3-coder"
	modelEntry := dshModelConfig(t, ProviderCredential{
		APIKey: "k", BaseURL: "https://vllm.intra/v1", Protocol: AgentCLIProtocolChat,
		Models: []domain.CLIModel{{ID: model, ContextWindow: 32768, MaxOutputTokens: 4096}},
	}, model)
	if got := string(modelEntry["contextWindow"]); got != "32768" {
		t.Errorf("contextWindow = %s, want 32768", got)
	}
	if got := string(modelEntry["maxTokens"]); got != "4096" {
		t.Errorf("maxTokens = %s, want 4096", got)
	}

	// The official Zhipu limit still applies when the user saved nothing.
	modelEntry = dshModelConfig(t, ProviderCredential{
		APIKey: "k", BaseURL: "https://open.bigmodel.cn/api/paas/v4", Protocol: AgentCLIProtocolChat,
	}, "glm-4.5-flash")
	if got := string(modelEntry["maxTokens"]); got != "98304" {
		t.Errorf("zhipu fallback maxTokens = %s, want 98304", got)
	}
}
