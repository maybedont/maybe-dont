package gateway

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/maybedont/maybe-dont/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
)

// trackingResponseHandler is a test double that records whether HandleResponse was called.
type trackingResponseHandler struct {
	called atomic.Int32
}

func (h *trackingResponseHandler) HandleResponse(_ context.Context, _ mcp.CallToolRequest, _ *mcp.CallToolResult) (ResponseValidationResults, error) {
	h.called.Add(1)
	return ResponseValidationResults{
		Allowed: true,
		Message: "tracking handler called",
		Results: []ResponseValidationResult{},
	}, nil
}

// TestResponseValidationSkipsEmptyContent verifies that response validation
// is skipped when the tool result has no content. The guard is in gateway.go
// (the `len(result.Content) > 0` condition), but we test the principle here:
// the response validation chain itself processes whatever it receives, so the
// caller (gateway) must gate on content presence.
//
// Note: nil result is not tested because result is guaranteed non-nil at the
// guard site in gateway.go. A nil result there would be a programming error
// that should panic (fail-fast), not be silently skipped.
func TestResponseValidationSkipsEmptyContent(t *testing.T) {
	tests := []struct {
		name          string
		content       []mcp.Content
		shouldProcess bool
		description   string
	}{
		{
			name:          "non-empty content is processed",
			content:       []mcp.Content{mcp.TextContent{Type: "text", Text: "some content"}},
			shouldProcess: true,
			description:   "Normal response with content should be validated",
		},
		{
			name:          "empty content slice is skipped",
			content:       []mcp.Content{},
			shouldProcess: false,
			description:   "Empty content means nothing to validate",
		},
		{
			name:          "nil content slice is skipped",
			content:       nil,
			shouldProcess: false,
			description:   "Nil content means nothing to validate",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logger := zaptest.NewLogger(t)
			sessionLogger := config.NewSessionLogger(logger)

			handler := &trackingResponseHandler{}
			chain := NewResponseValidationChain(sessionLogger, handler)

			req := mcp.CallToolRequest{
				Request: mcp.Request{Method: "tools/call"},
				Params:  mcp.CallToolParams{Name: "test_tool"},
			}

			result := &mcp.CallToolResult{Content: tt.content}

			// Simulate the gateway guard: only call chain if content is present.
			// This mirrors the condition in gateway.go:
			//   if g.responseValidationChain != nil && len(result.Content) > 0 {
			if chain != nil && len(result.Content) > 0 {
				chainResults, err := chain.Handle(context.Background(), req, result)
				require.NoError(t, err)
				assert.True(t, chainResults.Allowed)
			}

			if tt.shouldProcess {
				assert.Equal(t, int32(1), handler.called.Load(),
					"Handler should have been called: %s", tt.description)
			} else {
				assert.Equal(t, int32(0), handler.called.Load(),
					"Handler should NOT have been called: %s", tt.description)
			}
		})
	}
}

// TestResponseValidationChain_TopLevelOutcome verifies that the chain carries
// each handler's outcome to its merged result: a redact sets RecommendedAction
// to redact, a stronger recommendation from a later handler wins, and a
// handler that errors marks the result as failed open unless it was denied.
func TestResponseValidationChain_TopLevelOutcome(t *testing.T) {
	redacted := "[R]"
	redact := &stubResponseHandler{results: ResponseValidationResults{
		Allowed: true, RedactedContent: &redacted, RecommendedAction: config.PolicyActionRedact,
		Results: []ResponseValidationResult{{PolicyName: "r", Action: config.PolicyActionRedact}},
	}}
	auditOnlyDeny := &stubResponseHandler{results: ResponseValidationResults{
		Allowed: true, AuditModeBypass: true, RecommendedAction: config.PolicyActionDeny,
	}}
	auditOnlyRedact := &stubResponseHandler{results: ResponseValidationResults{
		Allowed: true, AuditModeBypass: true, RecommendedAction: config.PolicyActionRedact,
	}}
	deny := &stubResponseHandler{results: ResponseValidationResults{
		Allowed: false, RecommendedAction: config.PolicyActionDeny,
		Results: []ResponseValidationResult{{PolicyName: "d", Action: config.PolicyActionDeny}},
	}}

	tests := []struct {
		name            string
		handlers        []ResponseValidationHandler
		wantAllowed     bool
		wantRecommended config.PolicyAction
		wantBypass      bool
		wantFailedOpen  bool
	}{
		{name: "redact", handlers: []ResponseValidationHandler{redact}, wantAllowed: true, wantRecommended: config.PolicyActionRedact},
		{name: "audit_only deny then redact", handlers: []ResponseValidationHandler{auditOnlyDeny, redact}, wantAllowed: true, wantRecommended: config.PolicyActionDeny, wantBypass: true},
		{name: "redact then audit_only redact", handlers: []ResponseValidationHandler{redact, auditOnlyRedact}, wantAllowed: true, wantRecommended: config.PolicyActionRedact, wantBypass: true},
		{name: "handler error", handlers: []ResponseValidationHandler{&errorResponseHandler{}}, wantAllowed: true, wantFailedOpen: true},
		{name: "handler error then deny", handlers: []ResponseValidationHandler{&errorResponseHandler{}, deny}, wantAllowed: false, wantRecommended: config.PolicyActionDeny},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			chain := NewResponseValidationChain(config.NewSessionLogger(zaptest.NewLogger(t)), tt.handlers...)
			result := &mcp.CallToolResult{Content: []mcp.Content{mcp.TextContent{Type: "text", Text: "content"}}}
			results, err := chain.Handle(context.Background(), mcp.CallToolRequest{}, result)
			require.NoError(t, err)
			assert.Equal(t, tt.wantAllowed, results.Allowed)
			assert.Equal(t, tt.wantRecommended, results.RecommendedAction)
			assert.Equal(t, tt.wantBypass, results.AuditModeBypass)
			assert.Equal(t, tt.wantFailedOpen, results.FailedOpen)
		})
	}
}
