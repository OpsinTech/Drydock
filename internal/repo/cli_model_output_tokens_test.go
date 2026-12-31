package repo

import (
	"encoding/json"
	"strings"
	"testing"

	"agentflow/internal/domain"
)

// TestCLIModelMaxOutputTokensRoundTrip pins the per-model output cap a
// self-hosted gateway needs: it must survive a save/read cycle, because every
// agent CLI reads it back from the user's credential.
func TestCLIModelMaxOutputTokensRoundTrip(t *testing.T) {
	st, err := OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.PutUser(domain.User{LoginName: "output-tokens-owner"}); err != nil {
		t.Fatal(err)
	}
	user, ok := st.UserByLoginName("output-tokens-owner")
	if !ok {
		t.Fatal("missing user")
	}
	base, protocol := "https://gateway.example/v1", "chat"
	models := []domain.CLIModel{{ID: "qwen3-coder", ContextWindow: 32768, MaxOutputTokens: 8192}}
	if _, err := st.UpdateUserCredentials(user.ID, UserCredentialUpdate{AgentCLICredentials: map[string]AgentCLICredentialUpdate{
		"opencode": {APIKey: "oc-secret", BaseURL: &base, Protocol: &protocol, Models: &models},
	}}); err != nil {
		t.Fatal(err)
	}
	saved, ok := st.User(user.ID)
	if !ok {
		t.Fatal("missing saved user")
	}
	got := saved.AgentCLICredentials["opencode"].Models
	if len(got) != 1 || got[0].MaxOutputTokens != 8192 || got[0].ContextWindow != 32768 {
		t.Fatalf("model limits did not round-trip: %+v", got)
	}
}

// TestCLIModelMaxOutputTokensValidation keeps the bound in the same place as
// the context window bound: a negative or absurd value is a configuration
// mistake, not something to clamp silently.
func TestCLIModelMaxOutputTokensValidation(t *testing.T) {
	st, err := OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.PutUser(domain.User{LoginName: "output-tokens-validation"}); err != nil {
		t.Fatal(err)
	}
	user, ok := st.UserByLoginName("output-tokens-validation")
	if !ok {
		t.Fatal("missing user")
	}
	base, protocol := "https://gateway.example/v1", "chat"
	for _, test := range []struct {
		name    string
		context int64
		limit   int64
		wantErr string
	}{
		{name: "negative", limit: -1, wantErr: "最大输出长度"},
		{name: "too large", limit: domain.MaxConfiguredOutputTokens + 1, wantErr: "最大输出长度"},
		{name: "wider than context", context: 8192, limit: 16384, wantErr: "最大输出长度不能大于上下文大小"},
	} {
		t.Run(test.name, func(t *testing.T) {
			models := []domain.CLIModel{{ID: "qwen3-coder", ContextWindow: test.context, MaxOutputTokens: test.limit}}
			_, err := st.UpdateUserCredentials(user.ID, UserCredentialUpdate{AgentCLICredentials: map[string]AgentCLICredentialUpdate{
				"opencode": {APIKey: "oc-secret", BaseURL: &base, Protocol: &protocol, Models: &models},
			}})
			if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("invalid output limit was accepted or misreported: %v", err)
			}
		})
	}
}

// TestCLIModelLegacyJSONWithoutMaxOutputTokens proves an existing stored
// catalog keeps loading: the field is additive and defaults to "unset".
func TestCLIModelLegacyJSONWithoutMaxOutputTokens(t *testing.T) {
	var models []domain.CLIModel
	raw := `[{"id":"model-a","contextWindow":65536,"efforts":{"low":"low"}}]`
	if err := json.Unmarshal([]byte(raw), &models); err != nil {
		t.Fatal(err)
	}
	if len(models) != 1 {
		t.Fatalf("legacy catalog = %+v", models)
	}
	if models[0].ContextWindow != 65536 || models[0].MaxOutputTokens != 0 {
		t.Fatalf("legacy catalog lost its context window or invented an output limit: %+v", models[0])
	}
	encoded, err := json.Marshal(models[0])
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "maxOutputTokens") {
		t.Fatalf("an unset output limit must stay omitted: %s", encoded)
	}
}
