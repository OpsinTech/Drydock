package runtime

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"agentflow/internal/domain"
)

const (
	zcodeConfigPath      = ".zcode/cli/config.json"
	zcodeProviderDir     = ".zcode/v2"
	zcodePersonalFileEnv = "ZCODE_PERSONAL_PROVIDER_CONFIG_FILE"
	// zcodeDefaultBaseURL is BigModel's Anthropic-compatible endpoint.
	zcodeDefaultBaseURL = "https://open.bigmodel.cn/api/anthropic"
	zcodeDefaultModel   = "glm-5.3"
	zcodeRemoveKeyFile  = `rm -f "$` + zcodePersonalFileEnv + `"`

	// zcodeSOPDisallowedTools are the tools that wait for a person.
	zcodeSOPDisallowedTools = "AskUserQuestion EnterPlanMode ExitPlanMode"
	// zcodeChatDisallowedTools adds what acts outside the chat's MCP gateway:
	// shell, edits, web, sub-agents, background tasks and the JS REPL.
	zcodeChatDisallowedTools = zcodeSOPDisallowedTools + " Bash Edit Write WebFetch Agent SendMessage TaskOutput TaskStop mcp__node_repl__js"
)

// zcodeHostEnv are host settings that would redirect ZCode's providers or
// data. ZCode treats an empty value as set and fails on it, so the wrapper
// unsets them instead of relying on the empty overrides of agentCLIHostEnv.
var zcodeHostEnv = []string{
	"ZCODE_BUILTIN_PROVIDER_CONFIG_FILE", "ZCODE_BUILTIN_PROVIDER_BUNDLED_CONFIG_FILE", "ZCODE_STORAGE_DIR", "ZCODE_SESSION_DB_PATH",
	"ZCODE_BASE_URL", "ZCODE_ENDPOINT_ORIGIN", "ZCODE_OFFICIAL_ENDPOINT", "ZCODE_OFFICIAL_ENDPOINT_TOKEN", "ZCODE_API_KEY", "ZCODE_MODEL",
}

// isZCodeBigModelEndpoint reports whether baseURL is one of BigModel's own
// gateways, the only Chat Completions hosts that accept ZCode's `thinking`
// switch. Any other OpenAI-compatible server is treated as strict.
func isZCodeBigModelEndpoint(baseURL string) bool {
	endpoint, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil {
		return false
	}
	switch strings.ToLower(endpoint.Hostname()) {
	case "open.bigmodel.cn", "api.z.ai":
		return true
	}
	return false
}

// ZCode can rebuild its provider registry when a background agent starts or
// its result wakes the main agent. Keep the per-invocation file until exit.
var zcodeCleanupScript = "unset " + strings.Join(zcodeHostEnv, " ") + "; trap '" + zcodeRemoveKeyFile + `' EXIT; trap 'exit 129' HUP; trap 'exit 130' INT; trap 'exit 143' TERM; "$@"`

// zcodeMCPServer renders one MCP entry for ZCode, which drops a server that
// carries an unknown or null field, so only non-empty fields are copied.
func zcodeMCPServer(entry map[string]any) map[string]any {
	if url, _ := entry["url"].(string); url != "" {
		server := map[string]any{"type": "http", "url": url}
		if nonEmpty(entry["headers"]) {
			server["headers"] = entry["headers"]
		}
		return server
	}
	server := map[string]any{"type": "stdio", "command": entry["command"], "timeoutMs": 600000, "enabled": true}
	for _, key := range []string{"args", "cwd", "env"} {
		if nonEmpty(entry[key]) {
			server[key] = entry[key]
		}
	}
	return server
}

func nonEmpty(value any) bool {
	v := reflect.ValueOf(value)
	switch v.Kind() {
	case reflect.Invalid:
		return false
	case reflect.Slice, reflect.Map, reflect.String:
		return v.Len() > 0
	}
	return true
}

// applyZCodeCredential gives ZCode the key as a personal provider file that
// is removed when the invocation exits. ZCode requires a literal key in
// this private file, including when its background agents load the provider.
func applyZCodeCredential(home AgentCLIHome, homeEnv, key, baseURL, protocol, model, effort string, argv []string) ([]string, map[string]string, error) {
	// The private provider has no model of its own, so "CLI default" (sent as
	// "default") must name a real one: BigModel's coding model on the default
	// endpoint, while a custom endpoint has no model we could guess.
	if model == "" || model == "default" {
		if baseURL != "" {
			return nil, nil, fmt.Errorf("%s 需要指定模型", AgentCLILabel(AgentCLIZCode))
		}
		model = zcodeDefaultModel
	}
	apiType := map[string]string{AgentCLIProtocolChat: "openai-chat-completions", AgentCLIProtocolResponses: "openai-responses", AgentCLIProtocolMessages: "anthropic-messages"}[protocol]
	if baseURL == "" {
		baseURL, apiType = zcodeDefaultBaseURL, "anthropic-messages"
	}
	modelRules := []any{}
	if effort != "" {
		if err := domain.ValidateAgentEffort(effort, AgentCLIZCode); err != nil {
			return nil, nil, err
		}
		// A resumed session keeps its original selection. Override the
		// model's per-call mapping so the current turn uses the chosen effort,
		// and removing the rule restores that session's native default.
		wire := map[string]any{}
		switch apiType {
		case "anthropic-messages":
			wire["thinking"] = map[string]string{"type": "enabled"}
			wire["output_config"] = map[string]string{"effort": effort}
		case "openai-chat-completions":
			// Only the standard field: a strict OpenAI-compatible gateway
			// (vLLM and friends) rejects a request carrying unknown siblings,
			// and `thinking`/`reasoning` are not part of Chat Completions.
			wire["reasoning_effort"] = effort
			// BigModel's own gateway does accept the `thinking` switch on its
			// Chat Completions surface, so keep the native toggle there.
			if isZCodeBigModelEndpoint(baseURL) {
				wire["thinking"] = map[string]string{"type": "enabled"}
			}
		case "openai-responses":
			wire["reasoning"] = map[string]string{"effort": effort}
		}
		mapping, _ := json.Marshal(wire)
		modelRules = append(modelRules, map[string]any{
			"providerId": "agentflow", "modelId": model,
			"config": map[string]any{"optionSpecs": map[string]any{"reasoningLevel": map[string]string{"map": string(mapping)}}},
		})
	}
	providerConfig, err := json.MarshalIndent(map[string]any{"schemaVersion": 1, "config": map[string]any{
		"providerConfigRules": map[string]any{"providerRules": []any{map[string]any{"providerId": "agentflow", "config": map[string]any{
			"group":            "standard-personal",
			"access":           map[string]any{"type": "api-key", "apiKey": key},
			"api":              map[string]any{"type": apiType, "baseUrl": baseURL},
			"personalModelIds": []string{model},
		}}}},
		"modelConfigRules":      map[string]any{"providerModelRules": modelRules, "manualProviderModelRules": []any{}},
		"defaultModelSelection": map[string]any{"providerId": "agentflow", "modelId": model},
	}}, "", "  ")
	if err != nil {
		return nil, nil, err
	}
	// One file per call: concurrent calls in the same HOME must not delete each other's key.
	keyFile := zcodeProviderDir + "/provider_config." + newAgentCLISessionID() + ".json"
	if err := writeAgentCLIFile(home, keyFile, providerConfig); err != nil {
		return nil, nil, err
	}
	env := map[string]string{
		zcodePersonalFileEnv:  homeEnv + "/" + keyFile,
		"ZCODE_DATA_BASE_DIR": homeEnv,
		"USERPROFILE":         homeEnv,
	}
	return append([]string{"sh", "-c", zcodeCleanupScript, "zcode"}, argv...), env, nil
}

// CleanupZCodeCredentialFiles removes ephemeral ZCode provider key files left
// behind when a run terminates without executing its shell EXIT trap (for
// example SIGKILL). It is safe to call for non-ZCode providers and for HOMEs
// that have not created a key file. Every path component is validated beneath
// the trusted workspace/root so a sandboxed CLI cannot turn cleanup into an
// arbitrary host delete.
func CleanupZCodeCredentialFiles(sandbox Sandbox, workspace string, command CommandSpec) error {
	if command.Provider != AgentCLIZCode {
		return nil
	}
	if strings.TrimSpace(workspace) == "" && sandbox != nil {
		workspace = sandbox.Workspace()
	}
	workspace = strings.TrimSpace(workspace)
	if workspace == "" {
		return nil
	}
	workspace, err := filepath.Abs(workspace)
	if err != nil {
		return err
	}
	var homes []AgentCLIHome
	if command.PrivateHome {
		homes = append(homes, WorkspaceAgentCLIHome(workspace, PrivateHomeName(command)))
	} else if home := command.environment["HOME"]; home != "" {
		hostHome := home
		if sandboxDriver(sandbox) == "docker" && strings.HasPrefix(filepath.ToSlash(hostHome), "/workspace/") {
			hostHome = filepath.Join(workspace, filepath.FromSlash(strings.TrimPrefix(filepath.ToSlash(hostHome), "/workspace/")))
		}
		if rel, err := filepath.Rel(workspace, hostHome); err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && filepath.IsLocal(rel) {
			homes = append(homes, AgentCLIHome{Base: workspace, Rel: rel})
		}
	}
	// Private HOME is always used by agent CLI invocations; also clean the
	// command-selected HOME when it was logged in separately (Runner login).
	if len(homes) == 0 {
		name := PrivateHomeName(command)
		if _, statErr := os.Lstat(filepath.Join(workspace, ".agentflow", "private-home", name)); statErr == nil {
			homes = append(homes, WorkspaceAgentCLIHome(workspace, name))
		}
	}
	var errs []error
	for _, home := range homes {
		if err := removeZCodeProviderKeyFiles(home); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) == 0 {
		return nil
	}
	return fmt.Errorf("clean ZCode credential files: %w", joinErrors(errs))
}

func removeZCodeProviderKeyFiles(home AgentCLIHome) error {
	// Do not create a missing HOME just to clean it.
	info, err := os.Lstat(home.Path())
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("ZCode home is not a real directory: %s", home.Path())
	}
	root, err := openAgentCLIHome(home)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer root.Close()
	dir, err := root.Open(zcodeProviderDir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer dir.Close()
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasPrefix(entry.Name(), "provider_config.") || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		if err := root.Remove(zcodeProviderDir + "/" + entry.Name()); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

func joinErrors(errs []error) error {
	var out error
	for _, err := range errs {
		if err == nil {
			continue
		}
		if out == nil {
			out = err
			continue
		}
		out = fmt.Errorf("%v; %w", out, err)
	}
	return out
}

// zcodeStream: `zcode --output-format stream-json` prints one session event
// per line; text and reasoning arrive as deltas closed by an _end event that
// carries no text of its own.
type zcodeStream struct {
	main     zcodeTextStream
	children map[string]*zcodeChildStream
	pending  map[string][]map[string]any
}

type zcodeChildStream struct {
	stream ClaudeStream
	text   zcodeTextStream
}

type zcodeTextStream struct {
	text, reasoning strings.Builder
}

func (z *zcodeStream) translate(s *ClaudeStream, raw map[string]any) []string {
	session := stringValue(raw["sessionId"])
	kind := stringValue(raw["type"])
	payload, _ := raw["payload"].(map[string]any)
	if strings.HasPrefix(session, "sess_subagent_") {
		if child := z.children[session]; child != nil {
			return child.text.event(&child.stream, kind, payload)
		}
		// The child may start emitting before session.updated binds its ID.
		if kind == "model.streaming" || kind == "tool.updated" || kind == "turn.completed" || kind == "turn.failed" {
			if z.pending == nil {
				z.pending = make(map[string][]map[string]any)
			}
			z.pending[session] = append(z.pending[session], raw)
		}
		return nil
	}
	var out []string
	if s.SessionID == "" && session != "" {
		out = s.Init(session, "")
	}
	if session != "" && session != s.SessionID {
		return nil
	}
	if kind == "session.updated" && stringValue(payload["taskKind"]) == "subagent" {
		return append(out, z.subagent(s, payload)...)
	}
	if kind == "result" {
		usage, _ := raw["usage"].(map[string]any)
		s.SetUsage(int64Value(usage["inputTokens"]), int64Value(usage["outputTokens"]), int64Value(usage["cacheReadTokens"]), int64Value(usage["cacheWriteTokens"]), int64Value(usage["reasoningTokens"]))
		return append(out, s.Result(stringValue(raw["response"]), false)...)
	}
	return append(out, z.main.event(s, kind, payload)...)
}

func (z *zcodeStream) subagent(s *ClaudeStream, payload map[string]any) []string {
	call, task := stringValue(payload["toolCallId"]), stringValue(payload["taskId"])
	status, session := stringValue(payload["status"]), stringValue(payload["childSessionId"])
	if call == "" || task == "" || !strings.HasPrefix(session, "sess_subagent_") {
		return s.SubagentUpdate(call, task, status, "")
	}
	child := z.children[session]
	var out []string
	if child == nil {
		if z.children == nil {
			z.children = make(map[string]*zcodeChildStream)
		}
		child = &zcodeChildStream{stream: ClaudeStream{parent: call}}
		z.children[session] = child
		out = s.SubagentUpdate(call, task, "running", "")
		for _, frame := range z.pending[session] {
			childPayload, _ := frame["payload"].(map[string]any)
			out = append(out, child.text.event(&child.stream, stringValue(frame["type"]), childPayload)...)
		}
		delete(z.pending, session)
	}
	if status == "running" {
		return out
	}
	return append(out, s.SubagentUpdate(call, task, status, child.stream.LastText)...)
}

func (z *zcodeTextStream) event(s *ClaudeStream, kind string, payload map[string]any) []string {
	call := stringValue(payload["toolCallId"])
	if strings.HasPrefix(call, "tool_subagent_") && s.parent == "" {
		// The root also mirrors child tools for its own terminal interface.
		return nil
	}
	if call != "" && s.parent != "" {
		call = s.parent + "/" + call
	}
	var out []string
	switch kind {
	case "model.streaming":
		message := stringValue(payload["assistantMessageId"])
		switch stringValue(payload["kind"]) {
		case "text_delta":
			delta := stringValue(payload["delta"])
			z.text.WriteString(delta)
			out = append(out, s.Delta(message+"#text", "text", delta)...)
		case "text_end":
			out = append(out, s.Text(z.text.String())...)
			z.text.Reset()
		case "reasoning_delta":
			delta := stringValue(payload["delta"])
			z.reasoning.WriteString(delta)
			out = append(out, s.Delta(message+"#thinking", "thinking", delta)...)
		case "reasoning_end":
			out = append(out, s.Thinking(z.reasoning.String())...)
			z.reasoning.Reset()
		case "tool_call":
			out = append(out, s.ToolUse(call, stringValue(payload["toolName"]), payload["input"])...)
		}
	case "tool.updated":
		if stringValue(payload["kind"]) == "result" {
			result, _ := payload["result"].(map[string]any)
			success, _ := result["success"].(bool)
			out = append(out, s.ToolResult(call, !success, contentText(result["content"]))...)
		}
	case "turn.completed":
		if s.parent != "" {
			s.LastText = firstNonEmpty(stringValue(payload["response"]), s.LastText)
		}
	case "turn.failed":
		failure, _ := payload["error"].(map[string]any)
		message := stringValue(failure["message"])
		if message == "" {
			message = "ZCode 本轮执行失败"
		}
		// assistant_failure.go recognises a rejected key by this wording.
		if attribution, _ := failure["attribution"].(map[string]any); int64Value(attribution["statusCode"]) == 401 {
			message += " (HTTP 401)"
		}
		if s.parent == "" {
			out = append(out, s.Result(message, true)...)
		} else {
			s.LastText = message
		}
	}
	return out
}
