package httpapi

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"agentflow/internal/domain"
	"agentflow/internal/repo"

	"github.com/gin-gonic/gin"
)

// stubProbeCLIs puts a placeholder binary for every engine the chat probe may
// look up on PATH. Without it the probe would be reported as cli_missing on a
// developer machine that has no agent CLI installed, hiding the behaviour under
// test.
func stubProbeCLIs(t *testing.T) {
	t.Helper()
	bin := t.TempDir()
	for _, name := range []string{"codex", "claude", "opencode", "agy", "dsh", "kimi", "pi", "zcode", "codebuddy"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
	original := assistantCLIGlobalDirs
	assistantCLIGlobalDirs = []string{bin}
	t.Cleanup(func() { assistantCLIGlobalDirs = original })
}

// removeProbeCLIs hides every agent CLI from the lookup, so the probe must
// report that the server cannot run the conversation at all.
func removeProbeCLIs(t *testing.T) {
	t.Helper()
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("AGENTFLOW_MANAGED_CLI_ROOT", "")
	t.Setenv("AGENTFLOW_RUNTIME_CLI_DIR", t.TempDir())
	for _, name := range []string{"codex", "claude", "opencode", "agy", "dsh", "kimi", "pi", "zcode", "codebuddy"} {
		t.Setenv("AGENTFLOW_"+strings.ToUpper(name)+"_BIN", "")
	}
	original := assistantCLIGlobalDirs
	assistantCLIGlobalDirs = []string{bin}
	t.Cleanup(func() { assistantCLIGlobalDirs = original })
}

// probeRecorder captures what the gateway actually received.
type probeRecorder struct {
	mu       sync.Mutex
	requests []probeRecord
}

type probeRecord struct {
	method string
	path   string
	header http.Header
	body   map[string]any
}

func (r *probeRecorder) add(request *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	record := probeRecord{method: request.Method, path: request.URL.Path, header: request.Header.Clone()}
	raw, _ := io.ReadAll(io.LimitReader(request.Body, 1<<20))
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &record.body)
	}
	r.requests = append(r.requests, record)
}

// last returns the most recent recorded request.
func (r *probeRecorder) last(t *testing.T) probeRecord {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.requests) == 0 {
		t.Fatal("the gateway received no request")
	}
	return r.requests[len(r.requests)-1]
}

func (r *probeRecorder) paths() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, 0, len(r.requests))
	for _, record := range r.requests {
		out = append(out, record.path)
	}
	return out
}

// probeGateway starts a gateway that records every request and answers with the
// supplied handler.
func probeGateway(t *testing.T, handler func(w http.ResponseWriter, r *http.Request)) (*httptest.Server, *probeRecorder) {
	t.Helper()
	allowLoopbackEgress(t)
	recorder := &probeRecorder{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recorder.add(r)
		handler(w, r)
	}))
	t.Cleanup(server.Close)
	return server, recorder
}

// probeChat asks the endpoint for a completion check and returns the decoded
// result plus the raw body.
func probeChat(t *testing.T, handlers *usersHandlers, owner domain.User, payload map[string]any) (map[string]any, string) {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	c, response := workbenchContext(owner, http.MethodPost, "/", bytes.NewBuffer(raw))
	c.Params = gin.Params{{Key: "id", Value: strconv.FormatInt(owner.ID, 10)}}
	handlers.probeCLIModels(c)
	if response.Code != http.StatusOK {
		t.Fatalf("probe returned %d: %s", response.Code, response.Body.String())
	}
	var result map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatalf("probe result is not JSON: %v: %s", err, response.Body.String())
	}
	return result, response.Body.String()
}

// toolsOf returns the tools array of a recorded probe request.
func toolsOf(t *testing.T, record probeRecord) []any {
	t.Helper()
	tools, ok := record.body["tools"].([]any)
	if !ok || len(tools) == 0 {
		t.Fatalf("probe request carried no tools: %v", record.body)
	}
	return tools
}

// TestProbeChatWireFormatPerProtocol checks that the completion probe speaks
// each protocol correctly. A strict gateway rejects a tool declaration of the
// wrong shape, which would turn every probe into a false failure.
func TestProbeChatWireFormatPerProtocol(t *testing.T) {
	stubProbeCLIs(t)
	h, owner := workbenchFixture(t)
	handlers := &usersHandlers{deps: h.deps}
	server, recorder := probeGateway(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"ok":true}`)
	})

	cases := []struct {
		name     string
		payload  map[string]any
		path     string
		validate func(t *testing.T, record probeRecord)
	}{
		{
			name:    "chat completions",
			payload: map[string]any{"engine": "opencode", "protocol": "chat", "apiKey": "k", "baseUrl": server.URL + "/v1", "model": "qwen3-coder", "verifyChat": true},
			path:    "/v1/chat/completions",
			validate: func(t *testing.T, record probeRecord) {
				tool := toolsOf(t, record)[0].(map[string]any)
				if tool["type"] != "function" {
					t.Fatalf("tool type = %v", tool["type"])
				}
				function, ok := tool["function"].(map[string]any)
				if !ok || function["name"] != "ping_tool" {
					t.Fatalf("chat completions tool = %v", tool)
				}
				if record.header.Get("Authorization") != "Bearer k" {
					t.Fatalf("authorization header = %q", record.header.Get("Authorization"))
				}
			},
		},
		{
			name:    "responses",
			payload: map[string]any{"engine": "codex", "apiKey": "k", "baseUrl": server.URL + "/v1", "model": "gpt-5", "verifyChat": true},
			path:    "/v1/responses",
			validate: func(t *testing.T, record probeRecord) {
				tool := toolsOf(t, record)[0].(map[string]any)
				if tool["type"] != "function" || tool["name"] != "ping_tool" {
					t.Fatalf("responses tool = %v", tool)
				}
				if _, nested := tool["function"]; nested {
					t.Fatalf("responses tool must be flat, got %v", tool)
				}
			},
		},
		{
			name:    "anthropic messages",
			payload: map[string]any{"engine": "claude-code", "apiKey": "sk-anthropic", "baseUrl": server.URL, "model": "claude-sonnet", "verifyChat": true},
			path:    "/v1/messages",
			validate: func(t *testing.T, record probeRecord) {
				tool := toolsOf(t, record)[0].(map[string]any)
				if tool["name"] != "ping_tool" || tool["input_schema"] == nil {
					t.Fatalf("anthropic tool = %v", tool)
				}
				if record.header.Get("anthropic-version") == "" {
					t.Fatal("missing anthropic-version header")
				}
				if record.header.Get("x-api-key") != "sk-anthropic" {
					t.Fatalf("x-api-key = %q", record.header.Get("x-api-key"))
				}
			},
		},
		{
			name:    "gemini",
			payload: map[string]any{"engine": "agy", "protocol": "gemini", "apiKey": "gemini-key", "baseUrl": server.URL, "model": "gemini-3-pro", "verifyChat": true},
			path:    "/v1beta/models/gemini-3-pro:generateContent",
			validate: func(t *testing.T, record probeRecord) {
				tool := toolsOf(t, record)[0].(map[string]any)
				declarations, ok := tool["functionDeclarations"].([]any)
				if !ok || len(declarations) != 1 || declarations[0].(map[string]any)["name"] != "ping_tool" {
					t.Fatalf("gemini tool = %v", tool)
				}
				if record.header.Get("x-goog-api-key") != "gemini-key" {
					t.Fatalf("x-goog-api-key = %q", record.header.Get("x-goog-api-key"))
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result, body := probeChat(t, handlers, owner, tc.payload)
			if result["connected"] != true || result["source"] != "chat_probe" {
				t.Fatalf("probe result = %s", body)
			}
			record := recorder.last(t)
			if record.path != tc.path || record.method != http.MethodPost {
				t.Fatalf("gateway received %s %s, want POST %s", record.method, record.path, tc.path)
			}
			tc.validate(t, record)
		})
	}
}

// TestProbeChatFailureAttribution pins the actionable code for each way a plain
// gateway rejects a turn, so the user sees the real cause instead of an opaque
// conversation failure.
func TestProbeChatFailureAttribution(t *testing.T) {
	stubProbeCLIs(t)
	h, owner := workbenchFixture(t)
	handlers := &usersHandlers{deps: h.deps}

	for _, tc := range []struct {
		name       string
		payload    map[string]any
		status     int
		body       string
		code       string
		wantPath   string
		extraCheck func(t *testing.T, result map[string]any)
		// baseURLSuffix is appended to the gateway address; a Base URL that
		// already ends in /v1 is what Claude Code double-prefixes.
		baseURLSuffix string
	}{
		{
			name:     "responses unsupported",
			payload:  map[string]any{"engine": "codex", "apiKey": "k", "model": "gpt-5", "verifyChat": true},
			status:   http.StatusNotFound,
			body:     `{"error":"unknown endpoint"}`,
			code:     "responses_unsupported",
			wantPath: "/responses",
		},
		{
			name:          "duplicate v1 path",
			payload:       map[string]any{"engine": "claude-code", "apiKey": "k", "model": "claude-sonnet", "verifyChat": true},
			baseURLSuffix: "/v1",
			status:        http.StatusNotFound,
			body:          `{"error":"not found"}`,
			code:          "duplicate_v1_path",
			wantPath:      "/v1/v1/messages",
		},
		{
			name:     "tool calling unsupported",
			payload:  map[string]any{"engine": "opencode", "protocol": "chat", "apiKey": "k", "model": "qwen3-coder", "verifyChat": true},
			status:   http.StatusBadRequest,
			body:     `{"error":"tools is not supported, add --enable-auto-tool-choice and --tool-call-parser"}`,
			code:     "tool_call_unsupported",
			wantPath: "/chat/completions",
		},
		{
			name:     "context too long",
			payload:  map[string]any{"engine": "opencode", "protocol": "chat", "apiKey": "k", "model": "qwen3-coder", "verifyChat": true},
			status:   http.StatusBadRequest,
			body:     `{"error":"This model's maximum context length is 8192 tokens"}`,
			code:     "context_length_exceeded",
			wantPath: "/chat/completions",
		},
		{
			name:     "beta rejected",
			payload:  map[string]any{"engine": "claude-code", "apiKey": "k", "model": "claude-sonnet", "verifyChat": true},
			status:   http.StatusBadRequest,
			body:     `{"error":"unsupported anthropic-beta header"}`,
			code:     "beta_rejected",
			wantPath: "/v1/messages",
		},
		{
			name:     "credential rejected unauthorized",
			payload:  map[string]any{"engine": "opencode", "protocol": "chat", "apiKey": "k", "model": "qwen3-coder", "verifyChat": true},
			status:   http.StatusUnauthorized,
			body:     `{"error":"invalid api key"}`,
			code:     "credential_rejected",
			wantPath: "/chat/completions",
		},
		{
			name:     "credential rejected forbidden",
			payload:  map[string]any{"engine": "opencode", "protocol": "chat", "apiKey": "k", "model": "qwen3-coder", "verifyChat": true},
			status:   http.StatusForbidden,
			body:     `{"error":"model not allowed"}`,
			code:     "credential_rejected",
			wantPath: "/chat/completions",
		},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			server, recorder := probeGateway(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			})
			// The gateway only exists now, so point this case at it instead
			// of sharing one payload map between subtests.
			payload := make(map[string]any, len(tc.payload)+1)
			for key, value := range tc.payload {
				payload[key] = value
			}
			payload["baseUrl"] = server.URL + tc.baseURLSuffix
			result, body := probeChat(t, handlers, owner, payload)
			if result["code"] != tc.code {
				t.Fatalf("code = %v, want %s: %s", result["code"], tc.code, body)
			}
			if hint, _ := result["hint"].(string); strings.TrimSpace(hint) == "" {
				t.Fatalf("no actionable hint: %s", body)
			}
			if record := recorder.last(t); record.path != tc.wantPath {
				t.Fatalf("gateway received %s, want %s", record.path, tc.wantPath)
			}
			if tc.extraCheck != nil {
				tc.extraCheck(t, result)
			}
		})
	}
}

// TestProbeChatRejectsRedirects proves the probe will not follow a redirect,
// which would hand the credential to another host.
func TestProbeChatRejectsRedirects(t *testing.T) {
	stubProbeCLIs(t)
	h, owner := workbenchFixture(t)
	handlers := &usersHandlers{deps: h.deps}
	target, targetRecorder := probeGateway(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"ok":true}`)
	})
	server, _ := probeGateway(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", target.URL+"/chat/completions")
		w.WriteHeader(http.StatusFound)
	})
	result, body := probeChat(t, handlers, owner, map[string]any{
		"engine": "opencode", "protocol": "chat", "apiKey": "k", "model": "qwen3-coder",
		"baseUrl": server.URL, "verifyChat": true,
	})
	if result["code"] != "probe_redirected" || result["connected"] == true {
		t.Fatalf("redirect result = %s", body)
	}
	if paths := targetRecorder.paths(); len(paths) != 0 {
		t.Fatalf("probe followed the redirect to %v", paths)
	}
}

// TestProbeChatReportsMissingCLI covers an air-gapped server whose gateway
// answers fine but which cannot run the CLI at all.
func TestProbeChatReportsMissingCLI(t *testing.T) {
	h, owner := workbenchFixture(t)
	handlers := &usersHandlers{deps: h.deps}
	server, _ := probeGateway(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"ok":true}`)
	})
	// The CLI lookup must fail, so isolate it after the gateway exists.
	removeProbeCLIs(t)
	result, body := probeChat(t, handlers, owner, map[string]any{
		"engine": "opencode", "protocol": "chat", "apiKey": "k", "model": "qwen3-coder",
		"baseUrl": server.URL, "verifyChat": true,
	})
	if result["connected"] == true || result["cliMissing"] != true || result["code"] != "cli_missing" {
		t.Fatalf("missing CLI result = %s", body)
	}
	if hint, _ := result["hint"].(string); strings.TrimSpace(hint) == "" {
		t.Fatalf("missing CLI result has no hint: %s", body)
	}
}

// TestProbeChatRedactsCredential proves a gateway that echoes the auth header
// back cannot leak the key into the user's browser.
func TestProbeChatRedactsCredential(t *testing.T) {
	stubProbeCLIs(t)
	h, owner := workbenchFixture(t)
	handlers := &usersHandlers{deps: h.deps}
	const secret = "sk-probe-secret-xyz"
	server, _ := probeGateway(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":"invalid token Bearer `+secret+` / `+secret+`"}`)
	})
	for _, apiKey := range []string{secret, "Bearer " + secret} {
		result, body := probeChat(t, handlers, owner, map[string]any{
			"engine": "opencode", "protocol": "chat", "apiKey": apiKey, "model": "qwen3-coder",
			"baseUrl": server.URL, "verifyChat": true,
		})
		if strings.Contains(body, secret) {
			t.Fatalf("probe leaked the credential: %s", body)
		}
		if !strings.Contains(body, "[redacted]") {
			t.Fatalf("probe did not mark the redaction: %s", body)
		}
		if result["code"] != "credential_rejected" {
			t.Fatalf("code = %v: %s", result["code"], body)
		}
	}
}

// seedProbeCredential stores an agent CLI credential so the probe has a saved
// catalog and endpoint to compare the form against.
func seedProbeCredential(t *testing.T, st *repo.Store, owner domain.User, engine, apiKey, baseURL string, models []domain.CLIModel) {
	t.Helper()
	base, protocol := baseURL, "chat"
	update := repo.UserCredentialUpdate{AgentCLICredentials: map[string]repo.AgentCLICredentialUpdate{
		engine: {APIKey: apiKey, BaseURL: &base, Protocol: &protocol, Models: &models},
	}}
	if _, err := st.UpdateUserCredentials(owner.ID, update); err != nil {
		t.Fatal(err)
	}
}

// TestProbeConnectOnlySkipsStaleStoredModelOnNewBaseURL pins P1-1: a stored
// model names a model on the stored endpoint, so a connection test against a
// different Base URL must not send it there.
func TestProbeConnectOnlySkipsStaleStoredModelOnNewBaseURL(t *testing.T) {
	stubProbeCLIs(t)
	for _, test := range []struct {
		name    string
		baseURL string
		model   string
	}{
		{name: "another gateway", baseURL: "https://old.intra/v1", model: "old-model"},
		{name: "official endpoint", baseURL: "", model: "official-model"},
	} {
		t.Run(test.name, func(t *testing.T) {
			h, owner := workbenchFixture(t)
			handlers := &usersHandlers{deps: h.deps}
			seedProbeCredential(t, h.deps.repo, owner, "opencode", "old-secret", test.baseURL, []domain.CLIModel{{ID: test.model}})
			server, recorder := probeGateway(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/models") {
					_, _ = io.WriteString(w, `{"data":[{"id":"qwen3-coder"}]}`)
					return
				}
				w.WriteHeader(http.StatusTeapot)
			})
			result, body := probeChat(t, handlers, owner, map[string]any{
				"engine": "opencode", "protocol": "chat", "apiKey": "k",
				"baseUrl": server.URL + "/v1", "connectOnly": true,
			})
			if result["connected"] != true {
				t.Fatalf("connect-only result = %s", body)
			}
			for _, record := range recorder.requests {
				if record.method != http.MethodPost {
					continue
				}
				if model, _ := record.body["model"].(string); model == test.model {
					t.Fatalf("a stale stored model %q was sent to the new Base URL", model)
				}
			}
		})
	}
}

// TestProbeVerifyChatRequiresModelWhenNoneAvailable pins P1-1's other half: a
// completion cannot be verified without naming a model, and the CLI's default
// alias would fail for a reason that says nothing about the gateway.
func TestProbeVerifyChatRequiresModelWhenNoneAvailable(t *testing.T) {
	stubProbeCLIs(t)
	h, owner := workbenchFixture(t)
	handlers := &usersHandlers{deps: h.deps}
	server, recorder := probeGateway(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	})
	result, body := probeChat(t, handlers, owner, map[string]any{
		"engine": "opencode", "protocol": "chat", "apiKey": "k",
		"baseUrl": server.URL + "/v1", "verifyChat": true,
	})
	if result["code"] != "model_required" {
		t.Fatalf("code = %v: %s", result["code"], body)
	}
	if hint, _ := result["hint"].(string); strings.TrimSpace(hint) == "" {
		t.Fatalf("model_required carried no hint: %s", body)
	}
	if paths := recorder.paths(); len(paths) != 0 {
		t.Fatalf("model_required still reached the gateway: %v", paths)
	}
}

// TestProbeNonClaudeMessagesNotMisattributedAsDuplicateV1 keeps the Claude Code
// path diagnosis off engines that do not append /v1 themselves.
func TestProbeNonClaudeMessagesNotMisattributedAsDuplicateV1(t *testing.T) {
	stubProbeCLIs(t)
	h, owner := workbenchFixture(t)
	handlers := &usersHandlers{deps: h.deps}
	server, recorder := probeGateway(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"error":"not found"}`)
	})
	result, body := probeChat(t, handlers, owner, map[string]any{
		"engine": "opencode", "protocol": "messages", "apiKey": "k",
		"baseUrl": server.URL + "/v1", "model": "qwen3-coder", "verifyChat": true,
	})
	if result["code"] == "duplicate_v1_path" {
		t.Fatalf("a non-Claude messages engine was blamed for a duplicate /v1: %s", body)
	}
	if record := recorder.last(t); record.path != "/v1/messages" {
		t.Fatalf("gateway received %s, want /v1/messages", record.path)
	}
}

// TestProbeBetaRejectedScopedToClaudeAndSpecificErrors pins P1-2: a bare "beta"
// substring in a model name is not a rejected experimental request.
func TestProbeBetaRejectedScopedToClaudeAndSpecificErrors(t *testing.T) {
	stubProbeCLIs(t)
	h, owner := workbenchFixture(t)
	handlers := &usersHandlers{deps: h.deps}
	for _, test := range []struct {
		name    string
		payload map[string]any
	}{
		{
			name:    "chat engine mentions beta in a model id",
			payload: map[string]any{"engine": "opencode", "protocol": "chat", "apiKey": "k", "model": "qwen3-coder", "verifyChat": true},
		},
		{
			name:    "claude engine mentions beta in a model id",
			payload: map[string]any{"engine": "claude-code", "apiKey": "k", "model": "claude-sonnet", "verifyChat": true},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			server, _ := probeGateway(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":"model qwen-beta-2 / claude-beta-test does not exist"}`)
			})
			payload := make(map[string]any, len(test.payload)+1)
			for key, value := range test.payload {
				payload[key] = value
			}
			payload["baseUrl"] = server.URL
			result, body := probeChat(t, handlers, owner, payload)
			if result["code"] == "beta_rejected" {
				t.Fatalf("a model name containing beta was reported as a rejected beta request: %s", body)
			}
		})
	}
}

// TestProbeConnectOnlyFallsBackToModelList keeps the existing 「测试连接」 button
// working: with no model configured, a completion would be sent with the CLI's
// default alias and fail for the wrong reason, so the model list answers instead.
func TestProbeConnectOnlyFallsBackToModelList(t *testing.T) {
	stubProbeCLIs(t)
	h, owner := workbenchFixture(t)
	handlers := &usersHandlers{deps: h.deps}
	server, recorder := probeGateway(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/models") {
			_, _ = io.WriteString(w, `{"data":[{"id":"qwen3-coder"}]}`)
			return
		}
		w.WriteHeader(http.StatusTeapot)
	})
	result, body := probeChat(t, handlers, owner, map[string]any{
		"engine": "opencode", "protocol": "chat", "apiKey": "k",
		"baseUrl": server.URL + "/v1", "connectOnly": true,
	})
	if result["connected"] != true {
		t.Fatalf("connect-only result = %s", body)
	}
	for _, record := range recorder.requests {
		if record.method == http.MethodPost {
			t.Fatalf("connect-only sent a completion request: %s %v", record.path, record.body)
		}
	}
}

// TestProbeCodeBuddyCustomBaseURLConnectOnly pins the CodeBuddy probe path when
// a user points the CLI at a private gateway: the form's Base URL must be used
// as given (Chat Completions under /v1), a saved model must drive a real
// completion, and a rejection must never echo the key back to the browser.
func TestProbeCodeBuddyCustomBaseURLConnectOnly(t *testing.T) {
	stubProbeCLIs(t)
	h, owner := workbenchFixture(t)
	handlers := &usersHandlers{deps: h.deps}

	t.Run("custom base url verifies a completion", func(t *testing.T) {
		server, recorder := probeGateway(t, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"id":"chatcmpl-1","choices":[{"message":{"role":"assistant","content":"pong"}}]}`)
		})
		result, body := probeChat(t, handlers, owner, map[string]any{
			"engine": "codebuddy", "apiKey": "sk-codebuddy",
			"baseUrl": server.URL + "/v1", "model": "qwen3-coder",
			"connectOnly": true,
		})
		if result["connected"] != true || result["source"] != "chat_probe" {
			t.Fatalf("codebuddy connect-only result = %s", body)
		}
		record := recorder.last(t)
		if record.method != http.MethodPost || record.path != "/v1/chat/completions" {
			t.Fatalf("gateway received %s %s", record.method, record.path)
		}
		if got := record.header.Get("Authorization"); got != "Bearer sk-codebuddy" {
			t.Fatalf("authorization header = %q", got)
		}
		if record.body["model"] != "qwen3-coder" {
			t.Fatalf("probe used model %v", record.body["model"])
		}
	})

	t.Run("custom base url without a model falls back to the model list", func(t *testing.T) {
		server, recorder := probeGateway(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/models") {
				_, _ = io.WriteString(w, `{"data":[{"id":"qwen3-coder"}]}`)
				return
			}
			w.WriteHeader(http.StatusTeapot)
		})
		result, body := probeChat(t, handlers, owner, map[string]any{
			"engine": "codebuddy", "protocol": "chat", "apiKey": "sk-codebuddy",
			"baseUrl": server.URL + "/v1", "connectOnly": true,
		})
		if result["connected"] != true {
			t.Fatalf("codebuddy connect-only result = %s", body)
		}
		for _, record := range recorder.requests {
			if record.method == http.MethodPost {
				t.Fatalf("connect-only without a model sent a completion: %s %v", record.path, record.body)
			}
		}
	})

	t.Run("rejection never echoes the key", func(t *testing.T) {
		const secret = "sk-codebuddy-secret"
		server, _ := probeGateway(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":"invalid api key sk-codebuddy-secret"}`)
		})
		result, body := probeChat(t, handlers, owner, map[string]any{
			"engine": "codebuddy", "apiKey": secret,
			"baseUrl": server.URL + "/v1", "model": "qwen3-coder",
			"connectOnly": true,
		})
		if result["code"] != "credential_rejected" {
			t.Fatalf("codebuddy rejection code = %v: %s", result["code"], body)
		}
		if strings.Contains(body, secret) {
			t.Fatalf("probe echoed the credential: %s", body)
		}
	})
}
