package runtime

import (
	"net/url"
	"os"
	"strings"

	"agentflow/internal/domain"
)

// BindClaudeCodeCredential selects exactly one authentication variable for a
// personal key or gateway token. A runner's local login stays independent.
func BindClaudeCodeCredential(env map[string]string, credential, baseURL string) bool {
	return BindClaudeCodeCredentialWithCompat(env, credential, baseURL, false)
}

// BindClaudeCodeCredentialWithCompat additionally honours a per-invocation
// compatibility request, which is how the platform opt-in reaches remote
// runners and conversations.
func BindClaudeCodeCredentialWithCompat(env map[string]string, credential, baseURL string, disableBetas bool) bool {
	secret, mode := domain.SplitClaudeCodeCredential(credential)
	if secret == "" {
		return false
	}
	env["ANTHROPIC_API_KEY"] = ""
	env["ANTHROPIC_AUTH_TOKEN"] = ""
	env["CLAUDE_CODE_OAUTH_TOKEN"] = ""
	if mode == domain.ClaudeCodeAuthBearer {
		env["ANTHROPIC_AUTH_TOKEN"] = secret
	} else {
		env["ANTHROPIC_API_KEY"] = secret
	}
	BindClaudeCodeEndpointWithCompat(env, baseURL, disableBetas)
	return true
}

// claudeCompatibilityBetasEnv opts every non-Anthropic endpoint into the same
// compatibility surface DeepSeek needs. A self-hosted Anthropic-compatible
// gateway rejects inline beta tool definitions too, but the platform cannot
// detect that from the URL alone, so an operator enables it once.
const claudeCompatibilityBetasEnv = "AGENTFLOW_CLAUDE_COMPAT_DISABLE_BETAS"

// ClaudeCompatDisableBetasEnabled reports the operator opt-in. The same flag is
// stamped onto runner invocations and conversations so executors behave
// identically to the platform host.
func ClaudeCompatDisableBetasEnabled() bool {
	return strings.TrimSpace(os.Getenv(claudeCompatibilityBetasEnv)) == "1"
}

// BindClaudeCodeEndpoint configures the Anthropic Messages endpoint and its
// provider-specific protocol options for both local and runner invocations.
func BindClaudeCodeEndpoint(env map[string]string, baseURL string) {
	BindClaudeCodeEndpointWithCompat(env, baseURL, false)
}

// BindClaudeCodeEndpointWithCompat applies the endpoint for baseURL and, when
// disableBetas is set, the compatibility variables even without a local opt-in.
func BindClaudeCodeEndpointWithCompat(env map[string]string, baseURL string, disableBetas bool) {
	baseURL = strings.TrimSpace(baseURL)
	if baseURL == "" {
		baseURL = "https://api.anthropic.com"
	}
	env["ANTHROPIC_BASE_URL"] = baseURL
	// DeepSeek's Anthropic endpoint rejects inline beta tool definitions.
	// Prevent new deferred tool searches and strip beta fields when Claude
	// Code replays tool-search results already stored in older sessions.
	deepSeek := false
	if endpoint, err := url.Parse(baseURL); err == nil && strings.EqualFold(endpoint.Hostname(), "api.deepseek.com") {
		deepSeek = true
		setClaudeCompatibilityBetas(env)
	}
	// AGENTFLOW_CLAUDE_COMPAT_DISABLE_BETAS=1 extends that behaviour to any
	// self-hosted gateway. The official Anthropic API stays untouched so its
	// tool search keeps working.
	if !deepSeek && (disableBetas || ClaudeCompatDisableBetasEnabled()) {
		endpoint, err := url.Parse(baseURL)
		if err == nil && endpoint.Hostname() != "" && !strings.EqualFold(endpoint.Hostname(), "api.anthropic.com") {
			setClaudeCompatibilityBetas(env)
		}
	}
}

func setClaudeCompatibilityBetas(env map[string]string) {
	env["ENABLE_TOOL_SEARCH"] = "false"
	env["CLAUDE_CODE_DISABLE_EXPERIMENTAL_BETAS"] = "1"
}
