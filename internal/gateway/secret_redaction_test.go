package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/maybedont/maybe-dont/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeSecret is the credential every test in this file plants and then
// looks for in error text, log fields and tool results.
const fakeSecret = "FAKE_SECRET"

// closedPortEndpoint is an address nothing listens on, so a request to it
// fails with a network error that quotes the request URL.
const closedPortEndpoint = "http://127.0.0.1:1/v1/chat/completions"

// TestAIProviderNetworkErrorRedacted verifies that when an AI provider can't
// be reached, the error (as logged and as written to the audit log by
// formatAuditError) doesn't contain a credential that was in the request
// URL: validation.ai.query_params for openai and openai_compatible, and a
// key placed in the endpoint itself for anthropic.
func TestAIProviderNetworkErrorRedacted(t *testing.T) {
	tests := []struct {
		name        string
		provider    string
		endpoint    string
		queryParams map[string]string
	}{
		{
			name:        "openai with query params",
			provider:    ProviderOpenAI,
			endpoint:    closedPortEndpoint,
			queryParams: map[string]string{"api-key": fakeSecret},
		},
		{
			name:        "openai_compatible with query params",
			provider:    ProviderOpenAICompatible,
			endpoint:    closedPortEndpoint,
			queryParams: map[string]string{"api-key": fakeSecret, "api-version": "2024-01-01"},
		},
		{
			name:     "anthropic with key in endpoint",
			provider: ProviderAnthropic,
			endpoint: closedPortEndpoint + "?key=" + fakeSecret,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := &config.Config{}
			cfg.Validation.AI.Provider = tt.provider
			cfg.Validation.AI.Endpoint = tt.endpoint
			cfg.Validation.AI.QueryParams = tt.queryParams
			cfg.Validation.AI.APIKey = "test-key"
			cfg.Validation.AI.Model = "test-model"

			_, err := NewAIProviderClient(cfg).Generate(context.Background(), AIRequest{UserPrompt: "test"})
			require.Error(t, err)

			var providerErr *AIProviderError
			require.ErrorAs(t, err, &providerErr)
			assert.Equal(t, ErrCategoryAPIError, providerErr.Category)
			assert.Contains(t, err.Error(), "connection refused", "the cause should still say what went wrong")
			assert.Contains(t, err.Error(), "127.0.0.1:1", "host is kept for troubleshooting")
			assert.NotContains(t, err.Error(), fakeSecret)
			assert.NotContains(t, formatAuditError(classifyProviderError(err), err), fakeSecret)
		})
	}
}

// TestAIProviderStatusErrorRedacted verifies that when an AI provider (or a
// proxy in front of it) answers with an error body that echoes the API key,
// the key is absent from the error text and from the audit log text, while
// the HTTP status code is kept on the error for callers.
func TestAIProviderStatusErrorRedacted(t *testing.T) {
	providers := []struct {
		name     string
		provider string
		apiKey   string
	}{
		{"openai", ProviderOpenAI, "sk-" + fakeSecret},
		{"openai_compatible", ProviderOpenAICompatible, "sk-" + fakeSecret},
		{"anthropic", ProviderAnthropic, "sk-ant-" + fakeSecret},
	}
	statusCodes := []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusInternalServerError}

	for _, p := range providers {
		for _, status := range statusCodes {
			t.Run(fmt.Sprintf("%s %d", p.name, status), func(t *testing.T) {
				t.Parallel()
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(status)
					_, _ = fmt.Fprintf(w, `{"error":{"message":"Incorrect API key provided: %s","echo":"Authorization: Bearer %s","api_key":"%s"}}`,
						p.apiKey, p.apiKey, p.apiKey)
				}))
				defer server.Close()

				cfg := &config.Config{}
				cfg.Validation.AI.Provider = p.provider
				cfg.Validation.AI.Endpoint = server.URL
				cfg.Validation.AI.APIKey = p.apiKey
				cfg.Validation.AI.Model = "test-model"

				_, err := NewAIProviderClient(cfg).Generate(context.Background(), AIRequest{UserPrompt: "test"})
				require.Error(t, err)

				var providerErr *AIProviderError
				require.ErrorAs(t, err, &providerErr)
				assert.Equal(t, status, providerErr.StatusCode)
				assert.Contains(t, err.Error(), fmt.Sprintf("HTTP %d", status))
				assert.Contains(t, err.Error(), "Incorrect API key provided", "non-secret body text is kept")
				assert.NotContains(t, err.Error(), fakeSecret)
				assert.NotContains(t, formatAuditError(classifyProviderError(err), err), fakeSecret)
			})
		}
	}
}

// TestAIProviderStatusErrorSnippetBounded verifies that a long error body is
// cut to a short snippet, so a provider can't fill logs and audit entries
// with whatever it sends back.
func TestAIProviderStatusErrorSnippetBounded(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{"long plain body", fmt.Sprintf("%0500d", 0)},
		{"long body with a secret after the cut", fmt.Sprintf("%0300d token=%s", 0, fakeSecret)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer server.Close()

			cfg := &config.Config{}
			cfg.Validation.AI.Provider = ProviderOpenAICompatible
			cfg.Validation.AI.Endpoint = server.URL
			cfg.Validation.AI.APIKey = "test-key"
			cfg.Validation.AI.Model = "test-model"

			_, err := NewAIProviderClient(cfg).Generate(context.Background(), AIRequest{UserPrompt: "test"})
			var providerErr *AIProviderError
			require.ErrorAs(t, err, &providerErr)
			assert.LessOrEqual(t, len(providerErr.ResponseSnippet), maxResponseSnippetBytes+len("..."))
			assert.NotContains(t, err.Error(), fakeSecret)
		})
	}
}

// TestErrorLogFieldsRedacted verifies that the log field used for downstream
// and AI provider errors strips credentials from error text, including
// response bodies that mcp-go puts in its errors and URLs with schemes other
// than http(s).
func TestErrorLogFieldsRedacted(t *testing.T) {
	errs := []struct {
		name string
		err  error
	}{
		{"bearer token in body", errors.New("request failed with status 401: Bad credentials: Bearer ghp_FAKE")},
		{"token pair in body", errors.New("request failed with status 400: invalid token=" + fakeSecret)},
		{"websocket URL", errors.New(`Post "wss://host/mcp?token=` + fakeSecret + `": unsupported protocol scheme "wss"`)},
		{"provider error with raw cause", &AIProviderError{Category: ErrCategoryAPIError, Message: "network error", Cause: errors.New(`Post "http://h/x?api-key=` + fakeSecret + `": EOF`)}},
	}
	for _, tt := range errs {
		t.Run(tt.name, func(t *testing.T) {
			got := redactedErrorField(tt.err).String
			assert.NotEmpty(t, got)
			assert.NotContains(t, got, fakeSecret)
			assert.NotContains(t, got, "ghp_FAKE")
		})
	}
}

// TestGenerateAuditReport_ProviderErrorRedacted verifies that when the AI
// provider behind generate_audit_report fails with a body that echoes a
// credential, the error result returned to the agent doesn't contain it.
func TestGenerateAuditReport_ProviderErrorRedacted(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
	}{
		{"unauthorized echoing the key", http.StatusUnauthorized, `{"error":"Incorrect API key provided: sk-` + fakeSecret + `"}`},
		{"bad request echoing a token pair", http.StatusBadRequest, `bad request: token=` + fakeSecret},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer server.Close()

			auditPath := filepath.Join(t.TempDir(), "audit.log")
			entry := fmt.Sprintf(`{"level":"info","ts":%f,"msg":"Tool call audit","logger":"audit","audit":{"tool":{"name":"create_issue","client":"github","prefixed_name":"github__create_issue"},"action":"allow"}}`+"\n",
				float64(time.Now().Unix()))
			require.NoError(t, os.WriteFile(auditPath, []byte(entry), 0o644))

			cfg := &config.Config{}
			cfg.NativeTools.AuditLog.Enabled = true
			cfg.NativeTools.AuditLog.MaxEntries = 1000
			cfg.NativeTools.AuditReport.Enabled = true
			cfg.NativeTools.AuditReport.MaxEntries = 1000
			cfg.NativeTools.AuditReport.TimeoutSeconds = 30
			cfg.Validation.AI.Provider = ProviderOpenAICompatible
			cfg.Validation.AI.Endpoint = server.URL
			cfg.Validation.AI.APIKey = "sk-" + fakeSecret
			cfg.Validation.AI.Model = "test-model"

			handler := NewNativeToolsHandler(cfg, newTestLogger(t), auditPath)
			req := mcp.CallToolRequest{}
			req.Params.Name = ToolGenerateAuditReport
			req.Params.Arguments = map[string]any{}

			result, err := handler.handleGenerateAuditReport(context.Background(), req)
			require.NoError(t, err)
			require.True(t, result.IsError)
			text, ok := mcp.AsTextContent(result.Content[0])
			require.True(t, ok)
			assert.Contains(t, text.Text, "Failed to generate report")
			assert.NotContains(t, text.Text, fakeSecret)
		})
	}
}

// TestAIProviderStatusErrorConfiguredSecretsRedacted verifies that a provider
// error body echoing the configured api_key or a query_params value in a form
// no pattern recognizes (an Azure-style "api-key: <hex>" header echo, a bare
// value) still has them removed, because the provider strips its configured
// secrets verbatim.
func TestAIProviderStatusErrorConfiguredSecretsRedacted(t *testing.T) {
	const hexKey = "0123456789abcdef0123456789abcdef"
	const queryValue = "FAKEQUERYVALUE0123"
	providers := []string{ProviderOpenAI, ProviderOpenAICompatible, ProviderAnthropic}
	bodies := []struct {
		name string
		body string
	}{
		{"api-key header echo", "request headers: api-key: " + hexKey},
		{"x-api-key header echo", "x-api-key: " + hexKey},
		{"bare query param value", "unknown signature " + queryValue},
	}

	for _, provider := range providers {
		for _, b := range bodies {
			t.Run(provider+" "+b.name, func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(http.StatusUnauthorized)
					_, _ = w.Write([]byte(b.body))
				}))
				defer server.Close()

				cfg := &config.Config{}
				cfg.Validation.AI.Provider = provider
				cfg.Validation.AI.Endpoint = server.URL
				cfg.Validation.AI.APIKey = hexKey
				cfg.Validation.AI.QueryParams = map[string]string{"sig": queryValue, "api-version": "2024"}
				cfg.Validation.AI.Model = "test-model"

				_, err := NewAIProviderClient(cfg).Generate(context.Background(), AIRequest{UserPrompt: "test"})
				require.Error(t, err)
				for _, secret := range []string{hexKey, queryValue} {
					assert.NotContains(t, err.Error(), secret)
					assert.NotContains(t, formatAuditError(classifyProviderError(err), err), secret)
				}
			})
		}
	}
}

// TestAIResponseEngineErrorMessageRedacted verifies that when the AI provider
// fails during response validation, the rule result's message, which goes to
// the audit log, has credentials from the error text removed.
func TestAIResponseEngineErrorMessageRedacted(t *testing.T) {
	tests := []struct {
		name string
		err  error
	}{
		{"bearer token", errors.New("proxy said: Authorization: Bearer " + fakeSecret)},
		{"url with query", errors.New(`Post "https://h/v1?api-key=` + fakeSecret + `": EOF`)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockClient := NewMockAIProviderClient()
			mockClient.SetError(tt.err)
			engine := &AIResponsePolicyEngine{
				cfg:                 createTestResponseConfig(),
				maxRuleEvaluationMs: 30000,
				providerClient:      mockClient,
			}
			require.NoError(t, InitAIResponsePolicyEngine(context.Background(), newTestLogger(t), engine))
			require.NoError(t, engine.LoadPolicies([]config.AIResponsePolicy{
				{Name: "deny-rule", Prompt: "Deny check", Action: config.PolicyActionDeny},
			}, config.PolicyModeEnforce))

			toolResult := &mcp.CallToolResult{Content: []mcp.Content{mcp.TextContent{Type: "text", Text: "content"}}}
			results, err := engine.EvaluateResponse(context.Background(), createTestToolRequest("test_tool"), toolResult, nil)
			require.NoError(t, err)
			require.NotEmpty(t, results.Results)
			for _, r := range results.Results {
				assert.Contains(t, r.Message, "Failed to evaluate response policy")
				assert.NotContains(t, r.Message, fakeSecret)
				assert.NotContains(t, r.Error, fakeSecret)
			}
			assert.NotContains(t, results.Message, fakeSecret)
		})
	}
}

// TestAIProviderStatusErrorHeaderSecretsRedacted verifies that a value from
// validation.ai.headers, the only place some deployments put the credential
// (a custom auth header for a proxy), is removed from the error and audit
// text when the provider echoes it in a form no pattern recognizes.
func TestAIProviderStatusErrorHeaderSecretsRedacted(t *testing.T) {
	const headerValue = "FAKEHEADERVAL0123"
	tests := []struct {
		name     string
		provider string
	}{
		{"openai", ProviderOpenAI},
		{"openai_compatible", ProviderOpenAICompatible},
		{"anthropic", ProviderAnthropic},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte("rejected request headers: x-custom-auth: " + headerValue))
			}))
			defer server.Close()

			cfg := &config.Config{}
			cfg.Validation.AI.Provider = tt.provider
			cfg.Validation.AI.Endpoint = server.URL
			cfg.Validation.AI.Headers = map[string]string{"X-Custom-Auth": headerValue}
			cfg.Validation.AI.Model = "test-model"

			_, err := NewAIProviderClient(cfg).Generate(context.Background(), AIRequest{UserPrompt: "test"})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "x-custom-auth", "non-secret body text is kept")
			assert.NotContains(t, err.Error(), headerValue)
			assert.NotContains(t, formatAuditError(classifyProviderError(err), err), headerValue)
		})
	}
}

// TestGenerateAuditReport_RawErrorRedacted verifies that generate_audit_report
// redacts the error it returns to the agent itself, so a credential in an
// error that the provider client didn't redact (a provider that doesn't, or
// a wrapping layer that adds one) never reaches the tool result.
func TestGenerateAuditReport_RawErrorRedacted(t *testing.T) {
	tests := []struct {
		name string
		err  error
	}{
		{"bearer token", errors.New("proxy said: Authorization: Bearer " + fakeSecret)},
		{"url with query", errors.New(`Post "https://h/v1?api-key=` + fakeSecret + `": EOF`)},
		{"github token in provider cause", &AIProviderError{Category: ErrCategoryAPIError, Message: "network error", Cause: errors.New("bad credentials ghp_FAKE" + fakeSecret)}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			auditPath := filepath.Join(t.TempDir(), "audit.log")
			entry := fmt.Sprintf(`{"level":"info","ts":%f,"msg":"Tool call audit","logger":"audit","audit":{"tool":{"name":"create_issue","client":"github","prefixed_name":"github__create_issue"},"action":"allow"}}`+"\n",
				float64(time.Now().Unix()))
			require.NoError(t, os.WriteFile(auditPath, []byte(entry), 0o644))

			cfg := &config.Config{}
			cfg.NativeTools.AuditLog.Enabled = true
			cfg.NativeTools.AuditLog.MaxEntries = 1000
			cfg.NativeTools.AuditReport.Enabled = true
			cfg.NativeTools.AuditReport.MaxEntries = 1000
			cfg.NativeTools.AuditReport.TimeoutSeconds = 30
			cfg.Validation.AI.APIKey = "test-key"

			mockClient := NewMockAIProviderClient()
			mockClient.SetError(tt.err)
			handler := NewNativeToolsHandler(cfg, newTestLogger(t), auditPath)
			handler.newAIProviderClient = func(*config.Config) AIProviderClient { return mockClient }
			req := mcp.CallToolRequest{}
			req.Params.Name = ToolGenerateAuditReport
			req.Params.Arguments = map[string]any{}

			result, err := handler.handleGenerateAuditReport(context.Background(), req)
			require.NoError(t, err)
			require.True(t, result.IsError)
			text, ok := mcp.AsTextContent(result.Content[0])
			require.True(t, ok)
			assert.Contains(t, text.Text, "Failed to generate report")
			assert.NotContains(t, text.Text, fakeSecret)
		})
	}
}
