package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	"github.com/maybedont/maybe-dont/internal/config"
)

// e2eInjectedValidationFailure is the error text of failingToolValidationHandler.
const e2eInjectedValidationFailure = "injected validation handler failure"

// failingToolValidationHandler is a request validation handler that always
// errors, standing in for a validation chain failure.
type failingToolValidationHandler struct{}

func (failingToolValidationHandler) HandleToolCall(context.Context, mcp.CallToolRequest) (ValidationResults, error) {
	return ValidationResults{}, errors.New(e2eInjectedValidationFailure)
}

// e2eAIConfig configures an AI provider the tests replace with a mock before
// the gateway starts. The endpoint never resolves and the key is fake.
const e2eAIConfig = `validation:
  ai:
    provider: openai
    endpoint: "https://ai.example.invalid/v1/chat/completions"
    model: e2e-model
    api_key: "e2e-fake-key"
`

// requireSafeAuditEntry checks that an audit entry carries no downstream
// address, URL secret or downstream error text. The test client connects
// from loopback, so client_ip is dropped before checking for 127.0.0.1.
func requireSafeAuditEntry(t *testing.T, entry map[string]any, downstreamAddr string, forbidden ...string) {
	t.Helper()
	scrubbed := maps.Clone(entry)
	if upstream, ok := scrubbed["upstream_request"].(map[string]any); ok {
		upstream = maps.Clone(upstream)
		delete(upstream, "client_ip")
		scrubbed["upstream_request"] = upstream
	}
	raw, err := json.Marshal(scrubbed)
	require.NoError(t, err)
	line := string(raw)

	banned := append([]string{
		e2eURLSecret, downstreamAddr, "127.0.0.1", "EOF", "connection refused",
		"see the gateway log", "failed",
	}, forbidden...)
	for _, s := range banned {
		require.NotContains(t, line, s, "audit entry leaks %q", s)
	}
}

// waitForAuditEntries waits until the audit log holds want entries for toolName
// and returns them. Entries with audit_only AI results are written
// asynchronously, so a test can't read the log right after the call returns.
func waitForAuditEntries(t *testing.T, gw *e2eGateway, toolName string, want int) []map[string]any {
	t.Helper()
	var entries []map[string]any
	require.Eventually(t, func() bool {
		entries = gw.auditEntries(t, toolName)
		return len(entries) >= want
	}, 10*time.Second, 20*time.Millisecond, "expected %d audit entries for %s", want, toolName)
	require.Len(t, entries, want)
	return entries
}

// TestE2E_DownstreamFailureWritesAuditEntry verifies that a tool call that
// passes request policy but can't be completed still writes exactly one audit
// entry, with action=allow and a downstream_error class saying why, and that
// the entry holds no downstream address, URL secret or error text.
func TestE2E_DownstreamFailureWritesAuditEntry(t *testing.T) {
	tests := []struct {
		name string
		// setup starts the gateway and returns it, the tool to call, the
		// client to call it on and the downstream's address.
		setup         func(t *testing.T) (gw *e2eGateway, tool string, c *client.Client, addr string)
		priorEntries  int
		wantErrorText string
		wantClass     string
		// wantRecommended is empty when recommended_action must be omitted.
		wantRecommended string
		wantDuration    bool
	}{
		{
			name: "downstream JSON-RPC error",
			setup: func(t *testing.T) (*e2eGateway, string, *client.Client, string) {
				ts, yaml := startSecretURLDownstream(t, "remote", false)
				gw := startE2EGateway(t, yaml)
				return gw, "remote__reject", gw.connect(t, nil), ts.Listener.Addr().String()
			},
			wantErrorText:   e2eDownstreamRejection,
			wantClass:       "call",
			wantRecommended: "allow",
			wantDuration:    true,
		},
		{
			name: "transport failure after downstream closes",
			setup: func(t *testing.T) (*e2eGateway, string, *client.Client, string) {
				ts, yaml := startSecretURLDownstream(t, "remote", false)
				gw := startE2EGateway(t, yaml)
				c := gw.connect(t, nil)
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				_, err := callTool(ctx, c, "remote__echo", map[string]any{"message": "hi"})
				require.NoError(t, err, "call before the downstream closed")
				ts.CloseClientConnections()
				ts.Close()
				return gw, "remote__echo", c, ts.Listener.Addr().String()
			},
			priorEntries:    1,
			wantErrorText:   "call to downstream server 'remote' failed",
			wantClass:       "call",
			wantRecommended: "allow",
			wantDuration:    true,
		},
		{
			name: "connect refused on a new session",
			setup: func(t *testing.T) (*e2eGateway, string, *client.Client, string) {
				ts, yaml := startSecretURLDownstream(t, "remote", false)
				gw := startE2EGateway(t, yaml)
				// The gateway discovered the downstream at startup, so its tools
				// stay registered and the new session has to connect it.
				ts.CloseClientConnections()
				ts.Close()
				return gw, "remote__echo", gw.connect(t, nil), ts.Listener.Addr().String()
			},
			wantErrorText:   "failed to connect to downstream server 'remote'",
			wantClass:       "connect",
			wantRecommended: "allow",
		},
		{
			name: "pass-through downstream not connected for the session",
			setup: func(t *testing.T) (*e2eGateway, string, *client.Client, string) {
				ts, yaml := startSecretURLDownstream(t, "secure", true)
				gw := startE2EGateway(t, yaml)
				// Another session discovers the pass-through tools with
				// credentials, so they exist for a session that has none.
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				_, err := callTool(ctx, gw.connect(t, map[string]string{e2ePassThroughHeader: "s3cret"}), "secure__echo", map[string]any{"message": "hi"})
				require.NoError(t, err)
				return gw, "secure__echo", gw.connect(t, nil), ts.Listener.Addr().String()
			},
			priorEntries:    1,
			wantErrorText:   "not connected for this session",
			wantClass:       "not_connected",
			wantRecommended: "allow",
		},
		{
			name: "validation chain error",
			setup: func(t *testing.T) (*e2eGateway, string, *client.Client, string) {
				ts, yaml := startSecretURLDownstream(t, "remote", false)
				gw := startE2EGateway(t, yaml)
				// No request has reached the gateway yet, so nothing reads the
				// chain while it changes.
				gw.gw.validationChain.handlers = append(gw.gw.validationChain.handlers, failingToolValidationHandler{})
				return gw, "remote__echo", gw.connect(t, nil), ts.Listener.Addr().String()
			},
			wantErrorText: "request validation failed",
			wantClass:     "validation",
			// Evaluation didn't complete, so there is no recommendation.
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gw, tool, c, addr := tt.setup(t)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()

			res, err := callTool(ctx, c, tool, map[string]any{"message": "hi"})
			require.Contains(t, callErrorText(t, res, err), tt.wantErrorText)

			entries := waitForAuditEntries(t, gw, tool, tt.priorEntries+1)
			for _, prior := range entries[:tt.priorEntries] {
				assert.NotContains(t, prior, "downstream_error", "the earlier successful call has no downstream_error")
			}
			entry := entries[tt.priorEntries]
			assert.Equal(t, "allow", entry["action"])
			if tt.wantRecommended == "" {
				assert.NotContains(t, entry, "recommended_action")
			} else {
				assert.Equal(t, tt.wantRecommended, entry["recommended_action"])
			}
			assert.NotContains(t, entry, "action_reason")
			assert.Equal(t, tt.wantClass, entry["downstream_error"])

			toolInfo := entry["tool"].(map[string]any)
			if tt.wantDuration {
				assert.Contains(t, toolInfo, "duration_ms", "duration is set when the downstream call was attempted")
			} else {
				assert.NotContains(t, toolInfo, "duration_ms", "duration is only set when the downstream call was attempted")
			}

			requireSafeAuditEntry(t, entry, addr, e2eDownstreamRejection, e2eInjectedValidationFailure, "s3cret")
		})
	}
}

// callErrorText returns the error an agent sees for a failed call, whether
// it came back as a JSON-RPC error or as a tool result with isError set.
func callErrorText(t *testing.T, res *mcp.CallToolResult, err error) string {
	t.Helper()
	if err != nil {
		return err.Error()
	}
	require.True(t, res.IsError, "expected the call to fail")
	return toolText(t, res)
}

// TestE2E_ValidationChainErrorOnDeniedCall verifies that when one request
// validation handler errors but another denies the call, the entry is a plain
// request deny: no downstream_error, since policy blocked the call.
func TestE2E_ValidationChainErrorOnDeniedCall(t *testing.T) {
	_, yaml := startSecretURLDownstream(t, "remote", false)
	gw := startE2EGateway(t, yaml)
	gw.gw.validationChain.handlers = append(gw.gw.validationChain.handlers, failingToolValidationHandler{})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	res, err := callTool(ctx, gw.connect(t, nil), "remote__blocked", nil)
	require.Contains(t, callErrorText(t, res, err), "request validation failed")

	entry := waitForAuditEntries(t, gw, "remote__blocked", 1)[0]
	assert.Equal(t, "deny", entry["recommended_action"])
	assert.Equal(t, "deny", entry["action"])
	assert.Equal(t, "request_policy", entry["action_reason"])
	assert.NotContains(t, entry, "downstream_error")
}

// TestE2E_AuditOnlyAIPhaseDenyReachesTopLevelFields verifies that when every
// AI rule in a phase is audit_only, so the rules finish after the response is
// sent, a deny still reaches the single MCP audit entry as
// recommended_action=deny and action_reason=audit_mode, and an allow leaves
// the entry a plain allow.
func TestE2E_AuditOnlyAIPhaseDenyReachesTopLevelFields(t *testing.T) {
	const aiRule = `rules:
  - name: e2e-ai-rule
    prompt: Is this safe?
    action: deny
    message: e2e AI rule
`
	const requestAIAuditOnly = `request_validation:
  cel:
    enabled: false
  ai:
    enabled: true
    mode: audit_only
    rules_file: ai_rules.yaml
`
	const responseAIAuditOnly = `response_validation:
  cel:
    enabled: false
  ai:
    enabled: true
    mode: audit_only
    rules_file: ai_rules.yaml
`
	tests := []struct {
		name              string
		requestValidation string
		extraConfig       string
		requestPhase      bool
		aiAllows          bool
		wantRecommended   string
		wantReason        string
	}{
		{name: "request phase deny", requestValidation: requestAIAuditOnly, requestPhase: true, wantRecommended: "deny", wantReason: "audit_mode"},
		{name: "response phase deny", extraConfig: responseAIAuditOnly, wantRecommended: "deny", wantReason: "audit_mode"},
		{name: "request phase allow", requestValidation: requestAIAuditOnly, requestPhase: true, aiAllows: true, wantRecommended: "allow"},
		{name: "response phase allow", extraConfig: responseAIAuditOnly, aiAllows: true, wantRecommended: "allow"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, yaml := startSecretURLDownstream(t, "remote", false)
			mock := NewMockAIProviderClient()
			verdict := fmt.Sprintf(`{"allowed":%t,"message":"e2e verdict","redacted_content":""}`, tt.aiAllows)
			mock.SetResponse(AICompletionResult{ParsedJSON: json.RawMessage(verdict)})
			// The delay keeps the rules running after the call returns.
			mock.SetDelay(100 * time.Millisecond)
			gw := startE2EGatewayWithOptions(t, e2eGatewayOptions{
				downstreams:       yaml,
				requestValidation: tt.requestValidation,
				extraConfig:       tt.extraConfig + e2eAIConfig,
				files:             map[string]string{"ai_rules.yaml": aiRule},
				beforeStart: func(gw *Gateway) {
					if tt.requestPhase {
						gw.aiPolicyEngine.providerClient = mock
					} else {
						gw.aiResponsePolicyEngine.providerClient = mock
					}
				},
			})
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()

			res, err := callTool(ctx, gw.connect(t, nil), "remote__echo", map[string]any{"message": "hi"})
			require.NoError(t, err)
			require.Contains(t, toolText(t, res), "remote echo: hi")

			entry := waitForAuditEntries(t, gw, "remote__echo", 1)[0]
			assert.Equal(t, tt.wantRecommended, entry["recommended_action"])
			assert.Equal(t, "allow", entry["action"])
			if tt.wantReason == "" {
				assert.NotContains(t, entry, "action_reason")
			} else {
				assert.Equal(t, tt.wantReason, entry["action_reason"])
			}
		})
	}
}

// TestDeriveAllowedAuditActions_RedactWithAuditOnlyDeny verifies that a
// redacted response recommends deny when an audit_only rule in either phase
// would have denied, so the request and response phases rank the same way.
func TestDeriveAllowedAuditActions_RedactWithAuditOnlyDeny(t *testing.T) {
	redacted := "[R]"
	tests := []struct {
		name     string
		request  ValidationResults
		response ResponseValidationResults
	}{
		{
			name:     "request audit_only deny and response redact",
			request:  ValidationResults{Allowed: true, AuditModeBypass: true, RecommendedAction: config.PolicyActionDeny},
			response: ResponseValidationResults{Allowed: true, RedactedContent: &redacted, RecommendedAction: config.PolicyActionRedact},
		},
		{
			name:     "response redact and response audit_only deny",
			request:  ValidationResults{Allowed: true, RecommendedAction: config.PolicyActionAllow},
			response: ResponseValidationResults{Allowed: true, RedactedContent: &redacted, RecommendedAction: config.PolicyActionDeny},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			recommended, action, reason := deriveAllowedAuditActions(tt.request, &tt.response)
			assert.Equal(t, "deny", recommended)
			assert.Equal(t, "redact", action)
			assert.Equal(t, ActionReasonResponsePolicy, reason)
		})
	}
}

// TestE2E_DownstreamFailureKeepsAuditOnlyAIResults verifies that when the
// downstream can't be reached, the audit entry still waits for and records the
// audit_only AI request rule results, which finish after the call returns.
func TestE2E_DownstreamFailureKeepsAuditOnlyAIResults(t *testing.T) {
	ts, yaml := startSecretURLDownstream(t, "remote", false)
	mock := NewMockAIProviderClient()
	mock.SetDelay(100 * time.Millisecond)
	gw := startE2EGatewayWithOptions(t, e2eGatewayOptions{
		downstreams: yaml,
		requestValidation: `request_validation:
  cel:
    enabled: false
  ai:
    enabled: true
    mode: audit_only
    rules_file: ai_request_rules.yaml
`,
		extraConfig: e2eAIConfig,
		files: map[string]string{"ai_request_rules.yaml": `rules:
  - name: e2e-ai-request-rule
    prompt: Is this tool call safe?
    action: deny
    message: e2e AI request rule
`},
		beforeStart: func(gw *Gateway) { gw.aiPolicyEngine.providerClient = mock },
	})
	ts.CloseClientConnections()
	ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err := callTool(ctx, gw.connect(t, nil), "remote__echo", map[string]any{"message": "hi"})
	require.Error(t, err)

	entry := waitForAuditEntries(t, gw, "remote__echo", 1)[0]
	assert.Equal(t, "allow", entry["action"])
	assert.Equal(t, "connect", entry["downstream_error"])
	requestValidation, ok := entry["request_validation"].(map[string]any)
	require.True(t, ok, "entry should have request_validation: %v", entry)
	ai, ok := requestValidation["ai"].(map[string]any)
	require.True(t, ok, "entry should have the audit_only AI results: %v", requestValidation)
	results := ai["results"].([]any)
	require.Len(t, results, 1)
	assert.Equal(t, "e2e-ai-request-rule", results[0].(map[string]any)["rule"])
}

// e2eResponseValidation builds a response_validation block with the given CEL
// and AI phases; an empty phase is disabled.
func e2eResponseValidation(celMode, aiMode string) string {
	block := "response_validation:\n"
	if celMode != "" {
		block += fmt.Sprintf("  cel:\n    enabled: true\n    mode: %s\n    rules_file: cel_response_rules.yaml\n", celMode)
	} else {
		block += "  cel:\n    enabled: false\n"
	}
	if aiMode != "" {
		block += fmt.Sprintf("  ai:\n    enabled: true\n    mode: %s\n    rules_file: ai_response_rules.yaml\n", aiMode)
	} else {
		block += "  ai:\n    enabled: false\n"
	}
	return block
}

// e2eAuditOnlyEchoRequestRule makes every remote__echo call an audit_only
// request deny.
const e2eAuditOnlyEchoRequestRule = `request_validation:
  cel:
    enabled: true
    mode: audit_only
    rules_file: cel_request_audit_rules.yaml
  ai:
    enabled: false
`

// TestE2E_ResponseValidationReachesTopLevelAuditFields verifies that the
// top-level recommended_action, action and action_reason of an MCP tool call's
// audit entry reflect response validation (redact, audit_only deny, fail_open)
// as well as request validation, and that plain allows, request denies and
// response denies keep exactly the top-level fields they had before.
func TestE2E_ResponseValidationReachesTopLevelAuditFields(t *testing.T) {
	// The fields every MCP tool call entry has (method was added with prompt
	// and resource auditing); regression cases must match them exactly.
	baseKeys := []string{"source", "method", "validation_started", "created_at", "tool", "upstream_request", "action", "duration_ms", "total_blocked_ms"}

	// The audit_only AI response rule answers deny at once; the enforced one
	// allows after a delay, so the engine waits and sees the audit_only deny.
	aiAuditOnlyDenyMock := func() *MockAIProviderClient {
		mock := NewMockAIProviderClient()
		mock.SetGenerateFunc(func(_ context.Context, req AIRequest) (AICompletionResult, error) {
			if strings.Contains(req.UserPrompt, "AUDIT-ONLY-RULE") {
				return AICompletionResult{ParsedJSON: json.RawMessage(`{"allowed":false,"message":"would deny","redacted_content":""}`)}, nil
			}
			time.Sleep(200 * time.Millisecond)
			return AICompletionResult{ParsedJSON: json.RawMessage(`{"allowed":true,"message":"fine","redacted_content":""}`)}, nil
		})
		return mock
	}

	tests := []struct {
		name              string
		tool              string
		requestValidation string
		responseCEL       string // response CEL phase mode; empty disables it
		responseAI        string // response AI phase mode; empty disables it
		files             map[string]string
		mock              func() *MockAIProviderClient
		wantCallErr       string
		wantText          string
		wantRecommended   string // empty means the field is omitted
		wantAction        string
		wantReason        string // empty means the field is omitted
		wantKeys          []string
	}{
		{
			name:            "plain allow",
			tool:            "remote__echo",
			wantText:        "remote echo: hi",
			wantRecommended: "allow",
			wantAction:      "allow",
			wantKeys:        append(slices.Clone(baseKeys), "recommended_action", "request_validation"),
		},
		{
			name:            "request deny",
			tool:            "remote__blocked",
			wantCallErr:     "blocked by e2e rule",
			wantRecommended: "deny",
			wantAction:      "deny",
			wantReason:      "request_policy",
			wantKeys:        append(slices.Clone(baseKeys), "recommended_action", "action_reason", "request_validation"),
		},
		{
			name:        "enforced response deny",
			tool:        "remote__echo",
			responseCEL: "enforce",
			files: map[string]string{"cel_response_rules.yaml": `rules:
  - name: deny-echo
    expression: response.content[0].text.contains("echo")
    action: deny
    message: echo responses are denied
`},
			wantCallErr:     "echo responses are denied",
			wantRecommended: "deny",
			wantAction:      "deny",
			wantReason:      "response_policy",
			wantKeys:        append(slices.Clone(baseKeys), "recommended_action", "action_reason", "request_validation", "response_validation"),
		},
		{
			name:        "enforced CEL redact",
			tool:        "remote__echo",
			responseCEL: "enforce",
			files: map[string]string{"cel_response_rules.yaml": `rules:
  - name: redact-echo
    expression: response.content[0].text.contains("echo")
    action: redact
    message: echo redacted
    redaction_pattern: "echo"
    redaction_replacement: "[R]"
`},
			wantText:        "remote [R]: hi",
			wantRecommended: "redact",
			wantAction:      "redact",
			wantReason:      "response_policy",
		},
		{
			name:        "CEL audit_only response deny",
			tool:        "remote__echo",
			responseCEL: "enforce",
			files: map[string]string{"cel_response_rules.yaml": `rules:
  - name: deny-echo
    expression: response.content[0].text.contains("echo")
    action: deny
    mode: audit_only
    message: echo responses would be denied
`},
			wantText:        "remote echo: hi",
			wantRecommended: "deny",
			wantAction:      "allow",
			wantReason:      "audit_mode",
		},
		{
			name:        "enforced response rule error",
			tool:        "remote__echo",
			responseCEL: "enforce",
			files: map[string]string{"cel_response_rules.yaml": `rules:
  - name: broken-rule
    expression: response.content[5].text == "x"
    action: deny
    message: never matches
`},
			wantText:   "remote echo: hi",
			wantAction: "allow",
			wantReason: "fail_open",
		},
		{
			name:       "AI audit_only response deny",
			tool:       "remote__echo",
			responseAI: "enforce",
			files: map[string]string{"ai_response_rules.yaml": `rules:
  - name: ai-audit-only
    prompt: AUDIT-ONLY-RULE does this response leak anything?
    action: deny
    mode: audit_only
    message: would deny
  - name: ai-enforced
    prompt: ENFORCED-RULE does this response leak anything?
    action: deny
    message: denied
`},
			mock:            aiAuditOnlyDenyMock,
			wantText:        "remote echo: hi",
			wantRecommended: "deny",
			wantAction:      "allow",
			wantReason:      "audit_mode",
		},
		{
			name:        "enforced CEL redact and audit_only response deny",
			tool:        "remote__echo",
			responseCEL: "enforce",
			files: map[string]string{"cel_response_rules.yaml": `rules:
  - name: redact-echo
    expression: response.content[0].text.contains("echo")
    action: redact
    message: echo redacted
    redaction_pattern: "echo"
    redaction_replacement: "[R]"
  - name: audit-deny-echo
    expression: response.content[0].text.contains("hi")
    action: deny
    mode: audit_only
    message: would deny
`},
			wantText:        "remote [R]: hi",
			wantRecommended: "deny",
			wantAction:      "redact",
			wantReason:      "response_policy",
		},
		{
			name:              "request audit_mode and response redact",
			tool:              "remote__echo",
			requestValidation: e2eAuditOnlyEchoRequestRule,
			responseCEL:       "enforce",
			files: map[string]string{
				"cel_request_audit_rules.yaml": `rules:
  - name: audit-echo
    expression: get(request.params, "name", "") == "remote__echo"
    action: deny
    message: echo would be denied
`,
				"cel_response_rules.yaml": `rules:
  - name: redact-echo
    expression: response.content[0].text.contains("echo")
    action: redact
    message: echo redacted
    redaction_pattern: "echo"
    redaction_replacement: "[R]"
`,
			},
			wantText: "remote [R]: hi",
			// Fully enforced, the request rule would have denied the call.
			wantRecommended: "deny",
			wantAction:      "redact",
			wantReason:      "response_policy",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, yaml := startSecretURLDownstream(t, "remote", false)
			var mock *MockAIProviderClient
			if tt.mock != nil {
				mock = tt.mock()
			}
			extra := e2eResponseValidation(tt.responseCEL, tt.responseAI)
			if tt.responseAI != "" {
				extra += e2eAIConfig
			}
			gw := startE2EGatewayWithOptions(t, e2eGatewayOptions{
				downstreams:       yaml,
				requestValidation: tt.requestValidation,
				extraConfig:       extra,
				files:             tt.files,
				beforeStart: func(gw *Gateway) {
					if mock != nil {
						gw.aiResponsePolicyEngine.providerClient = mock
					}
				},
			})
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()

			res, err := callTool(ctx, gw.connect(t, nil), tt.tool, map[string]any{"message": "hi"})
			if tt.wantCallErr != "" {
				// A policy denial comes back as a tool result with isError set.
				require.NoError(t, err)
				require.True(t, res.IsError)
				require.Contains(t, toolText(t, res), tt.wantCallErr)
			} else {
				require.NoError(t, err)
				require.Contains(t, toolText(t, res), tt.wantText)
			}

			entry := waitForAuditEntries(t, gw, tt.tool, 1)[0]
			if tt.wantRecommended == "" {
				assert.NotContains(t, entry, "recommended_action")
			} else {
				assert.Equal(t, tt.wantRecommended, entry["recommended_action"])
			}
			assert.Equal(t, tt.wantAction, entry["action"])
			if tt.wantReason == "" {
				assert.NotContains(t, entry, "action_reason")
			} else {
				assert.Equal(t, tt.wantReason, entry["action_reason"])
			}
			assert.NotContains(t, entry, "downstream_error")
			if tt.wantKeys != nil {
				assert.ElementsMatch(t, tt.wantKeys, slices.Collect(maps.Keys(entry)))
			}
		})
	}
}

// TestHandleToolCall_SessionFailureWritesAuditEntry verifies that an allowed
// tool call that fails because the caller has no gateway session, or its
// session is gone, writes one audit entry with downstream_error=session_expired.
// Neither path is reachable through the HTTP server, which rejects such
// requests first, so HandleToolCall is called directly.
func TestHandleToolCall_SessionFailureWritesAuditEntry(t *testing.T) {
	tests := []struct {
		name string
		ctx  context.Context
	}{
		{name: "no session", ctx: context.Background()},
		{name: "session no longer exists", ctx: context.WithValue(context.Background(), testSessionIDKey, "gone-session")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logger := config.NewSessionLogger(zaptest.NewLogger(t))
			auditWriter := &mockAuditWriter{}
			gw := &Gateway{
				logger:          logger,
				auditWriter:     auditWriter,
				config:          &config.Config{},
				validationChain: NewToolValidationChain(),
				clientManager:   NewClientManagerWithTimeout(context.Background(), logger, time.Minute),
			}

			req := mcp.CallToolRequest{}
			req.Params.Name = "remote__echo"
			_, err := gw.HandleToolCall(tt.ctx, req)
			var expired *SessionExpiredError
			require.ErrorAs(t, err, &expired)

			entries := auditWriter.getEntries()
			require.Len(t, entries, 1)
			assert.Equal(t, "allow", entries[0].Action)
			assert.Equal(t, DownstreamErrorSessionExpired, entries[0].DownstreamError)
			assert.Nil(t, entries[0].Tool.DurationMs)
		})
	}
}
