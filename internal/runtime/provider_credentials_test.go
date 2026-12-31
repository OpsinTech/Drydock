package runtime

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentflow/internal/domain"
)

func TestProviderCredentialBindingIsolation(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "host-openai")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "host-anthropic")
	t.Setenv("CODEBUDDY_API_KEY", "host-codebuddy")
	t.Setenv("CODEX_HOME", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	creds := RunCredentials{CodeBuddy: CodeBuddyCredential{APIKey: "codebuddy-user-secret", InternetEnvironment: "ioa"}, Codex: ProviderCredential{APIKey: "codex-user-secret", BaseURL: "https://codex.example/v1"}, ClaudeCode: ProviderCredential{APIKey: "claude-user-secret", BaseURL: "https://claude.example"}}
	for _, kind := range []string{"codebuddy", "codex", "claude-code"} {
		t.Run(kind, func(t *testing.T) {
			workspace := t.TempDir()
			sb := &localSandbox{workspace: workspace}
			command, err := providerForKind(kind).Prepare(providerInvocation{Executor: domain.ExecutorDefinition{Binary: kind}, Prompt: "test", Driver: "local"})
			if err != nil {
				t.Fatal(err)
			}
			bound, err := bindCommand(t.Context(), sb, workspace, command, creds)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(strings.Join(bound.Argv, " "), "user-secret") {
				t.Fatal("key leaked into command arguments")
			}
			if bound.environment["OPENAI_API_KEY"] != "" || bound.environment["ANTHROPIC_AUTH_TOKEN"] != "" {
				t.Fatal("host credentials not cleared")
			}
			home := bound.environment["HOME"]
			if !strings.HasPrefix(home, workspace+string(os.PathSeparator)) {
				t.Fatal("provider home not isolated")
			}
			if skip := bound.environment["CODEBUDDY_SKIP_BUILTIN_MARKETPLACE"]; (kind == "codebuddy") != (skip == "1") {
				t.Fatalf("CODEBUDDY_SKIP_BUILTIN_MARKETPLACE = %q for %s", skip, kind)
			}
			if kind == "codebuddy" {
				if bound.environment["CODEBUDDY_API_KEY"] != "codebuddy-user-secret" || bound.environment["CODEBUDDY_INTERNET_ENVIRONMENT"] != "ioa" || bound.environment["CODEX_API_KEY"] != "" || bound.environment["ANTHROPIC_API_KEY"] != "" {
					t.Fatal("CodeBuddy credential routing failed")
				}
				bound.Argv = []string{"sh", "-c", `test "$CODEBUDDY_API_KEY" = codebuddy-user-secret && test "$CODEBUDDY_INTERNET_ENVIRONMENT" = ioa && test -z "$CODEX_API_KEY" && test -z "$ANTHROPIC_API_KEY" && printf ok`}
			} else if kind == "codex" {
				if bound.environment["CODEX_API_KEY"] != "codex-user-secret" || bound.environment["ANTHROPIC_API_KEY"] != "" || bound.environment["CODEX_HOME"] != filepath.Join(home, ".codex") {
					t.Fatal("Codex credential routing failed")
				}
				if !strings.Contains(strings.Join(bound.Argv, " "), "https://codex.example/v1") {
					t.Fatal("custom Codex endpoint missing")
				}
				bound.Argv = []string{"sh", "-c", `test "$CODEX_API_KEY" = codex-user-secret && test -z "$ANTHROPIC_API_KEY" && test -z "$OPENAI_API_KEY" && printf ok`}
			} else {
				if bound.environment["ANTHROPIC_API_KEY"] != "claude-user-secret" || bound.environment["ANTHROPIC_BASE_URL"] != "https://claude.example" || bound.environment["CODEX_API_KEY"] != "" || bound.environment["CLAUDE_CONFIG_DIR"] != filepath.Join(home, ".claude") {
					t.Fatal("Claude credential routing failed")
				}
				bound.Argv = []string{"sh", "-c", `test "$ANTHROPIC_API_KEY" = claude-user-secret && test -z "$CODEX_API_KEY" && test -z "$ANTHROPIC_AUTH_TOKEN" && printf ok`}
			}
			output, err := sb.Exec(context.Background(), bound, nil)
			if err != nil || strings.TrimSpace(output) != "ok" {
				t.Fatalf("subprocess environment failed: %v", err)
			}
			// Without a responsible user's key, no host credential may be reused.
			_, err = bindCommand(t.Context(), sb, workspace, command, RunCredentials{})
			if err == nil || !strings.Contains(err.Error(), "未配置") {
				t.Fatal("missing user key must fail before any CLI can reuse host login")
			}
		})
	}
	plain, err := bindCommand(t.Context(), &localSandbox{workspace: t.TempDir()}, t.TempDir(), CommandSpec{Argv: []string{"true"}}, creds)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"CODEBUDDY_API_KEY", "CODEX_API_KEY", "ANTHROPIC_API_KEY"} {
		if plain.environment[key] != "" {
			t.Fatal("plain command received provider credentials")
		}
	}
	redacted := compactCommand([]string{"docker", "exec", "-e", "CODEX_API_KEY=codex-user-secret", "-e", "ANTHROPIC_API_KEY=claude-user-secret"})
	if strings.Contains(redacted, "user-secret") {
		t.Fatal("process telemetry leaked provider credentials")
	}
}

func TestClaudeCodeBearerCredentialBinding(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "host-key")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "host-token")
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "host-login")
	workspace := t.TempDir()
	sandbox := &localSandbox{workspace: workspace}
	command := CommandSpec{
		Argv:     []string{"sh", "-c", `test "$ANTHROPIC_AUTH_TOKEN" = fixture-gateway-token && test -z "$ANTHROPIC_API_KEY" && test -z "$CLAUDE_CODE_OAUTH_TOKEN"`},
		Provider: "claude-code", CredentialBindings: []CredentialBinding{BindClaudeCode},
	}
	creds := RunCredentials{ClaudeCode: ProviderCredential{APIKey: " bEaReR  fixture-gateway-token ", BaseURL: "https://gateway.example/anthropic"}}
	bound, err := bindCommand(t.Context(), sandbox, workspace, command, creds)
	if err != nil {
		t.Fatal(err)
	}
	if bound.environment["ANTHROPIC_BASE_URL"] != creds.ClaudeCode.BaseURL {
		t.Fatal("Claude gateway endpoint was lost")
	}
	if _, err := sandbox.Exec(t.Context(), bound, nil); err != nil {
		t.Fatalf("subprocess did not receive exactly the personal Bearer token: %v", err)
	}
	if strings.Contains(compactCommand([]string{"docker", "exec", "-e", "ANTHROPIC_AUTH_TOKEN=fixture-gateway-token"}), "fixture-gateway-token") {
		t.Fatal("process telemetry exposed the Bearer token")
	}
}

func TestClaudeCodeEndpointOnlyDisablesToolSearchForDeepSeek(t *testing.T) {
	for _, tt := range []struct {
		baseURL, wantURL, wantToolSearch, wantDisableBetas string
	}{
		{" https://api.deepseek.com/anthropic ", "https://api.deepseek.com/anthropic", "false", "1"},
		{"", "https://api.anthropic.com", "auto", ""},
		{"https://api.deepseek.com.example.org/anthropic", "https://api.deepseek.com.example.org/anthropic", "auto", ""},
	} {
		env := map[string]string{"ENABLE_TOOL_SEARCH": "auto"}
		BindClaudeCodeEndpoint(env, tt.baseURL)
		if env["ANTHROPIC_BASE_URL"] != tt.wantURL || env["ENABLE_TOOL_SEARCH"] != tt.wantToolSearch || env["CLAUDE_CODE_DISABLE_EXPERIMENTAL_BETAS"] != tt.wantDisableBetas {
			t.Errorf("base URL %q configured incorrectly: %v", tt.baseURL, env)
		}
	}
}

// TestClaudeCodeCompatibilityBetasFromInvocation covers the per-invocation
// variant: a runner cannot read the platform's environment, so the opt-in is
// carried on the invocation itself and must apply without any local env.
func TestClaudeCodeCompatibilityBetasFromInvocation(t *testing.T) {
	t.Setenv(claudeCompatibilityBetasEnv, "")
	for _, tt := range []struct {
		name, baseURL                       string
		disableBetas                        bool
		wantToolSearch, wantDisableBetasEnv string
	}{
		{name: "custom gateway with the invocation flag", baseURL: "https://claude.intra/anthropic", disableBetas: true, wantToolSearch: "false", wantDisableBetasEnv: "1"},
		{name: "custom gateway without the flag", baseURL: "https://claude.intra/anthropic", wantToolSearch: "auto"},
		{name: "official API with the invocation flag", baseURL: "https://api.anthropic.com", disableBetas: true, wantToolSearch: "auto"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			env := map[string]string{"ENABLE_TOOL_SEARCH": "auto"}
			BindClaudeCodeEndpointWithCompat(env, tt.baseURL, tt.disableBetas)
			if env["ENABLE_TOOL_SEARCH"] != tt.wantToolSearch || env["CLAUDE_CODE_DISABLE_EXPERIMENTAL_BETAS"] != tt.wantDisableBetasEnv {
				t.Fatalf("base URL %q configured incorrectly: %v", tt.baseURL, env)
			}
		})
	}
}

// TestConversationCommandStampsClaudeCompatibility makes sure the platform's
// opt-in reaches a conversation running on a remote runner.
func TestConversationCommandStampsClaudeCompatibility(t *testing.T) {
	command := CommandSpec{Argv: []string{"claude", "-p"}, Provider: "claude-code", CredentialBindings: []CredentialBinding{BindClaudeCode}}
	credentials := RunCredentials{ClaudeCode: ProviderCredential{APIKey: "key", BaseURL: "https://claude.intra"}}
	t.Setenv(claudeCompatibilityBetasEnv, "1")
	if got := ConversationCommandFor(command, credentials); !got.Credentials.ClaudeCode.DisableBetas {
		t.Fatal("the opt-in was not stamped onto the conversation command")
	}
	t.Setenv(claudeCompatibilityBetasEnv, "")
	if got := ConversationCommandFor(command, credentials); got.Credentials.ClaudeCode.DisableBetas {
		t.Fatal("the flag was stamped without the opt-in")
	}
	other := CommandSpec{Argv: []string{"codex"}, Provider: "codex", CredentialBindings: []CredentialBinding{BindCodex}}
	t.Setenv(claudeCompatibilityBetasEnv, "1")
	if got := ConversationCommandFor(other, credentials); got.Credentials.ClaudeCode.DisableBetas {
		t.Fatal("a non-Claude command was stamped")
	}
}

// TestClaudeCodeMaxOutputTokensEnvironment covers the per-response cap: Claude
// Code has no flag for it, so it travels in the environment and only when the
// resolved value is a plausible token count.
func TestClaudeCodeMaxOutputTokensEnvironment(t *testing.T) {
	models := []domain.CLIModel{{ID: "claude-sonnet-4"}, {ID: "capped", MaxOutputTokens: 8192}}
	if got := ClaudeCodeModelMaxOutputTokens(models, "capped"); got != 8192 {
		t.Fatalf("resolved %d for a configured model", got)
	}
	if got := ClaudeCodeModelMaxOutputTokens(models, "claude-sonnet-4"); got != 0 {
		t.Fatalf("resolved %d for an unconfigured model", got)
	}
	if got := ClaudeCodeModelMaxOutputTokens(models, "unknown"); got != 0 {
		t.Fatalf("resolved %d for an unknown model", got)
	}
	for _, tt := range []struct {
		name  string
		limit int64
		want  string
	}{
		{name: "unset", limit: 0, want: ""},
		{name: "configured", limit: 8192, want: "8192"},
		{name: "out of range", limit: domain.MaxConfiguredOutputTokens + 1, want: ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			spec, err := providerForKind("claude-code").Prepare(providerInvocation{
				Executor: domain.ExecutorDefinition{Binary: "claude"},
				Prompt:   "test",
				Driver:   "docker",
				Options:  InvocationOptions{ClaudeMaxOutputTokens: tt.limit},
			})
			if err != nil {
				t.Fatal(err)
			}
			if got := spec.environment[ClaudeMaxOutputTokensEnv]; got != tt.want {
				t.Fatalf("%s = %q, want %q", ClaudeMaxOutputTokensEnv, got, tt.want)
			}
		})
	}
}

// TestClaudeCodeCompatibilityBetasOptIn covers the operator switch for a
// self-hosted Anthropic-compatible gateway: the platform cannot recognise such
// a host, so disabling the beta surface has to be explicit, and it must never
// touch the official API.
func TestClaudeCodeCompatibilityBetasOptIn(t *testing.T) {
	for _, tt := range []struct {
		name, baseURL                       string
		optIn                               bool
		wantToolSearch, wantDisableBetasEnv string
	}{
		{name: "custom gateway without the switch", baseURL: "https://claude.intra/anthropic", wantToolSearch: "auto"},
		{name: "custom gateway with the switch", baseURL: "https://claude.intra/anthropic", optIn: true, wantToolSearch: "false", wantDisableBetasEnv: "1"},
		{name: "official API with the switch", baseURL: "https://api.anthropic.com", optIn: true, wantToolSearch: "auto"},
		{name: "default endpoint with the switch", baseURL: "", optIn: true, wantToolSearch: "auto"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if tt.optIn {
				t.Setenv(claudeCompatibilityBetasEnv, "1")
			} else {
				t.Setenv(claudeCompatibilityBetasEnv, "")
			}
			env := map[string]string{"ENABLE_TOOL_SEARCH": "auto"}
			BindClaudeCodeEndpoint(env, tt.baseURL)
			if env["ENABLE_TOOL_SEARCH"] != tt.wantToolSearch || env["CLAUDE_CODE_DISABLE_EXPERIMENTAL_BETAS"] != tt.wantDisableBetasEnv {
				t.Fatalf("base URL %q configured incorrectly: %v", tt.baseURL, env)
			}
		})
	}
}
