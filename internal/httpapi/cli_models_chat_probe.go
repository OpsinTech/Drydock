package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"agentflow/internal/domain"
	"agentflow/internal/repo"
	"agentflow/internal/runtime"
)

// cliProbeHTTPClient overrides the guarded chat probe client in tests. When
// nil, the probe uses an egress-guarded client that refuses redirects.
var cliProbeHTTPClient *http.Client

// cliProbeBodyLimit bounds how much of a gateway error body is read.
const cliProbeBodyLimit = 64 << 10

// cliProbeMaxOutput is deliberately tiny: the probe proves the protocol, not
// the model's quality, and a self-hosted gateway may cap output very low.
const cliProbeMaxOutput = 16

// probeCLIChat performs the optional completion check for 「获取可用模型」 and
// 「测试连接」. done=false means the probe does not apply and the caller should
// keep its normal model-listing flow.
func (h *usersHandlers) probeCLIChat(ctx context.Context, userID int64, engine, protocol, authMode, apiKey, baseURL, storedBaseURL, requestedModel string, verifyChat, clearedForNewEndpoint bool) (cliModelProbeResult, bool) {
	missingCLI := cliProbeMissingCLI(engine)
	if strings.TrimSpace(baseURL) == "" {
		// An official endpoint has its own connectivity path: keep it, unless
		// the caller explicitly asked to verify a completion.
		if !verifyChat {
			return cliModelProbeResult{}, false
		}
		result := cliModelProbeResult{
			Error: "请先在个人配置中填写 Base URL",
			Code:  "base_url_required",
		}
		if missingCLI != "" {
			result.CLIMissing = true
			result.Code = "cli_missing"
			result.Error = missingCLI
			result.Hint = cliProbeMissingCLIHint
		}
		return result, true
	}
	// A saved model names a model on the saved endpoint. Probing a different
	// Base URL with it would report a failure that belongs to the old gateway.
	requested := strings.TrimSpace(requestedModel)
	if requested == assistantDefaultModel {
		requested = ""
	}
	model := requested
	if model == "" && probeSameModelEndpoint(engine, protocol, baseURL, storedBaseURL) {
		model = probeChatModel("", h.repo, userID, engine)
	}
	if model == assistantDefaultModel || model == "" {
		if verifyChat {
			// A completion sent under the CLI's default alias fails for a
			// reason that says nothing about the gateway.
			result := cliModelProbeResult{
				Code:  "model_required",
				Error: "请先选择一个模型，再验证对话",
				Hint:  "先点「获取可用模型」或手动添加模型，选中后再测试。",
			}
			if missingCLI != "" {
				result.CLIMissing = true
				result.Code = "cli_missing"
				result.Error = missingCLI
				result.Hint = cliProbeMissingCLIHint
			}
			return result, true
		}
		// Nothing names a model yet, so a completion would be sent under the
		// CLI's default alias and fail for the wrong reason. The model list
		// still answers a plain connection test.
		return cliModelProbeResult{}, false
	}
	if strings.TrimSpace(apiKey) == "" {
		return cliProbeMissingAPIKeyResult(engine, clearedForNewEndpoint), true
	}
	result := probeCLIChatEndpoint(ctx, engine, protocol, authMode, apiKey, baseURL, model)
	if missingCLI != "" {
		// The endpoint may well be compatible; the server still cannot run it.
		result.CLIMissing = true
		if result.Connected {
			result.Connected = false
			result.Code = "cli_missing"
			result.Error = missingCLI
		}
		if result.Hint == "" {
			result.Hint = cliProbeMissingCLIHint
		}
	}
	return result, true
}

// cliProbeMissingCLIHint points an air-gapped installation at the pre-baked
// image, because every other remedy needs egress.
const cliProbeMissingCLIHint = "当前服务器未预装该 CLI。内网环境请用 deploy/Dockerfile.intranet 构建预装镜像，或在有网络的环境安装后再离线分发。"

// cliProbeMissingCLI returns the user-facing message when this server has no
// binary for the engine, and "" when it is installed.
func cliProbeMissingCLI(engine string) string {
	if _, err := resolveAssistantEngineBin(engine); errors.Is(err, errAssistantCLIMissing) {
		return err.Error()
	}
	return ""
}

// probeChatModel picks the model to probe: the caller's choice, else the first
// model saved for the engine, else the CLI's default alias.
func probeChatModel(requested string, store *repo.Store, userID int64, engine string) string {
	if model := strings.TrimSpace(requested); model != "" && model != assistantDefaultModel {
		return model
	}
	if store != nil {
		if user, ok := store.User(userID); ok {
			for _, model := range assistantEngineCustomModels(user, engine) {
				if id := strings.TrimSpace(model.ID); id != "" && id != assistantDefaultModel {
					return id
				}
			}
		}
	}
	return assistantDefaultModel
}

// probeCLIChatEndpoint sends one minimal completion over the protocol the CLI
// will use, so a rejection names the real cause instead of surfacing later as
// an opaque conversation failure.
func probeCLIChatEndpoint(ctx context.Context, engine, protocol, authMode, apiKey, baseURL, model string) cliModelProbeResult {
	request, errorCode, err := cliProbeRequest(engine, protocol, authMode, apiKey, baseURL, model)
	if err != nil {
		return cliModelProbeResult{Error: err.Error(), Code: errorCode}
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	client := cliProbeHTTPClient
	if client == nil {
		client = approvalHTTPClientFactory(20 * time.Second)
	}
	resp, err := client.Do(request.WithContext(ctx))
	if err != nil {
		if ctx.Err() != nil {
			return cliModelProbeResult{Error: "连接测试超时，请检查 Base URL 和网络后重试", Code: "probe_timeout"}
		}
		return cliModelProbeResult{Error: "无法连接模型服务：" + redactProbeError(err.Error(), apiKey), Code: "probe_unreachable"}
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, cliProbeBodyLimit))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return cliModelProbeResult{Connected: true, Source: "chat_probe"}
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return cliModelProbeResult{
			Code:  "probe_redirected",
			Error: fmt.Sprintf("模型服务返回重定向 HTTP %d，已拒绝跟随", resp.StatusCode),
			Hint:  "请把 Base URL 直接指向提供接口的地址，而不是会跳转的地址。",
		}
	}
	return cliProbeFailure(engine, protocol, baseURL, apiKey, resp.StatusCode, string(body))
}

// cliProbeRequest builds the probe request for the wire protocol in use.
func cliProbeRequest(engine, protocol, authMode, apiKey, baseURL, model string) (*http.Request, string, error) {
	endpoint := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if endpoint == "" {
		return nil, "base_url_required", errors.New("请先在个人配置中填写模型服务的 Base URL")
	}
	if !strings.HasPrefix(endpoint, "https://") && !strings.HasPrefix(endpoint, "http://") {
		return nil, "base_url_invalid", errors.New("Base URL 必须以 http:// 或 https:// 开头")
	}
	var path string
	var payload map[string]any
	headers := map[string]string{"Content-Type": "application/json"}
	// A Claude Code credential may carry its scheme; every other protocol
	// takes the bare secret.
	secret, credentialMode := domain.SplitClaudeCodeCredential(apiKey)
	if secret == "" {
		return nil, "credential_invalid", errors.New("API Key 格式无效")
	}
	switch {
	case engine == assistantEngineCodex || protocol == runtime.AgentCLIProtocolResponses:
		path = "/responses"
		payload = map[string]any{
			"model":             model,
			"input":             "ping",
			"max_output_tokens": cliProbeMaxOutput,
			"tools":             []any{cliProbeTool("openai-responses")},
		}
		headers["Authorization"] = "Bearer " + secret
	case engine == assistantEngineClaude || protocol == runtime.AgentCLIProtocolMessages:
		path = "/v1/messages"
		// Claude Code appends /v1/messages to ANTHROPIC_BASE_URL, so a Base URL
		// that already ends in /v1 really does produce /v1/v1/messages. The
		// probe must reproduce that instead of hiding it, or a user only finds
		// out when the first conversation fails. Other engines that speak
		// Messages follow the model-list convention instead.
		if engine != assistantEngineClaude && strings.HasSuffix(endpoint, "/v1") {
			path = "/messages"
		}
		payload = map[string]any{
			"model":      model,
			"max_tokens": cliProbeMaxOutput,
			"messages":   []any{map[string]any{"role": "user", "content": "ping"}},
			"tools":      []any{cliProbeTool("anthropic")},
		}
		headers["anthropic-version"] = "2023-06-01"
		if mode := credentialMode; authMode == domain.ClaudeCodeAuthBearer || mode == domain.ClaudeCodeAuthBearer {
			headers["Authorization"] = "Bearer " + secret
		} else {
			headers["x-api-key"] = secret
		}
	case engine == runtime.AgentCLIAntigravity && protocol == runtime.AgentCLIProtocolGemini:
		base, err := domain.NormalizeAntigravityGeminiBaseURL(endpoint)
		if err != nil {
			return nil, "base_url_invalid", err
		}
		if base == "" {
			base = domain.GeminiAPIBaseURL
		}
		endpoint = base
		path = "/v1beta/models/" + url.PathEscape(model) + ":generateContent"
		payload = map[string]any{
			"contents":         []any{map[string]any{"role": "user", "parts": []any{map[string]any{"text": "ping"}}}},
			"generationConfig": map[string]any{"maxOutputTokens": cliProbeMaxOutput},
			"tools":            []any{map[string]any{"functionDeclarations": []any{cliProbeTool("gemini")}}},
		}
		headers["x-goog-api-key"] = secret
	default:
		path = "/chat/completions"
		payload = map[string]any{
			"model":      model,
			"max_tokens": cliProbeMaxOutput,
			"messages":   []any{map[string]any{"role": "user", "content": "ping"}},
			"tools":      []any{cliProbeTool("openai-chat")},
		}
		headers["Authorization"] = "Bearer " + secret
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil, "probe_failed", err
	}
	request, err := http.NewRequest(http.MethodPost, endpoint+path, bytes.NewReader(encoded))
	if err != nil {
		return nil, "base_url_invalid", errors.New("Base URL 不是有效的服务地址")
	}
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	return request, "", nil
}

// cliProbeTool is a single dummy function, because CLIs drive every turn
// through tool calls: a gateway without tool support would otherwise appear
// healthy and then fail on the first real message. Each protocol declares a
// tool differently, so the shape has to match the wire or a strict gateway
// rejects the probe itself.
func cliProbeTool(shape string) map[string]any {
	const name = "ping_tool"
	const description = "loopforge connectivity probe"
	parameters := map[string]any{"type": "object", "properties": map[string]any{}}
	switch shape {
	case "openai-responses":
		// Responses declares the function inline, without a nested object.
		return map[string]any{"type": "function", "name": name, "description": description, "parameters": parameters}
	case "anthropic":
		return map[string]any{"name": name, "description": description, "input_schema": parameters}
	case "gemini":
		return map[string]any{"name": name, "description": description, "parameters": parameters}
	default:
		// Chat Completions nests the declaration under "function".
		return map[string]any{
			"type":     "function",
			"function": map[string]any{"name": name, "description": description, "parameters": parameters},
		}
	}
}

// cliProbeFailure classifies a non-2xx answer. Every message is built from the
// status and the gateway's own words, never from the credential.
func cliProbeFailure(engine, protocol, baseURL, apiKey string, status int, body string) cliModelProbeResult {
	detail := redactProbeError(cliProbeDetail(body), apiKey)
	if detail == "" {
		detail = http.StatusText(status)
	}
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return cliModelProbeResult{
			Code:  "credential_rejected",
			Error: fmt.Sprintf("模型服务拒绝了凭据（HTTP %d）：%s", status, detail),
			Hint:  "请确认 API Key 属于这个 Base URL，且账号有该模型的权限。",
		}
	}
	lower := strings.ToLower(body)
	responsesProbe := engine == assistantEngineCodex || protocol == runtime.AgentCLIProtocolResponses
	if (status == http.StatusNotFound || status == http.StatusMethodNotAllowed || status == http.StatusNotImplemented) && responsesProbe {
		return cliModelProbeResult{
			Code:  "responses_unsupported",
			Error: fmt.Sprintf("该服务没有提供 Responses 接口（HTTP %d）", status),
			Hint:  "Codex 固定使用 Responses 协议。请改用支持 /v1/responses 的网关，或改用 Chat Completions 的 CLI（如 DSH、OpenCode）。",
		}
	}
	if status == http.StatusNotFound && engine == assistantEngineClaude && strings.HasSuffix(strings.TrimRight(strings.TrimSpace(baseURL), "/"), "/v1") {
		return cliModelProbeResult{
			Code:  "duplicate_v1_path",
			Error: fmt.Sprintf("请求打到了重复的 /v1 路径（HTTP %d）", status),
			Hint:  "Base URL 已经以 /v1 结尾，Claude Code 会再拼一次。请去掉 Base URL 末尾的 /v1。",
		}
	}
	if status == http.StatusBadRequest || status == http.StatusUnprocessableEntity {
		if containsAny(lower, "tool-call-parser", "auto-tool-choice", "tool_choice", "function calling", "tools is not supported", "unsupported tool") {
			return cliModelProbeResult{
				Code:  "tool_call_unsupported",
				Error: fmt.Sprintf("该服务不接受工具调用请求（HTTP %d）：%s", status, detail),
				Hint:  "Agent CLI 每轮都依赖工具调用。请在 vLLM 启动参数加 --enable-auto-tool-choice --tool-call-parser <parser>，或换用支持工具调用的模型/网关。",
			}
		}
		if containsAny(lower, "maximum context length", "max_model_len", "context_length_exceeded", "context length") {
			return cliModelProbeResult{
				Code:  "context_length_exceeded",
				Error: fmt.Sprintf("请求超出模型上下文（HTTP %d）：%s", status, detail),
				Hint:  "请在模型配置里填写与部署一致的上下文大小（--max-model-len），CLI 会据此裁剪历史。",
			}
		}
		if engine == assistantEngineClaude && containsAny(lower, "anthropic-beta", "tool_search", "beta is not supported", "unsupported beta") {
			return cliModelProbeResult{
				Code:  "beta_rejected",
				Error: fmt.Sprintf("该服务拒绝了实验性 beta 请求（HTTP %d）：%s", status, detail),
				Hint:  "设置 AGENTFLOW_CLAUDE_COMPAT_DISABLE_BETAS=1 后重启平台，Claude Code 会关闭 beta 工具与 tool_search。",
			}
		}
	}
	return cliModelProbeResult{
		Code:  "probe_failed",
		Error: fmt.Sprintf("模型服务返回 HTTP %d：%s", status, detail),
		Hint:  "对照服务端日志确认该模型是否已加载，以及协议是否与所选一致。",
	}
}

// cliProbeDetail keeps a short, single-line excerpt of a gateway error body.
func cliProbeDetail(body string) string {
	const limit = 240
	text := strings.Join(strings.Fields(body), " ")
	if runes := []rune(text); len(runes) > limit {
		text = string(runes[:limit]) + "…"
	}
	return text
}

// redactProbeError removes the credential from anything shown to the user. A
// gateway may echo an auth header back, and a stored Claude credential carries
// its scheme, so both the raw value and the bare secret are scrubbed.
func redactProbeError(text, apiKey string) string {
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" {
		return text
	}
	text = strings.ReplaceAll(text, apiKey, "[redacted]")
	if secret, _ := domain.SplitClaudeCodeCredential(apiKey); secret != "" && secret != apiKey {
		text = strings.ReplaceAll(text, secret, "[redacted]")
	}
	return text
}

func containsAny(text string, needles ...string) bool {
	for _, needle := range needles {
		if strings.Contains(text, needle) {
			return true
		}
	}
	return false
}
