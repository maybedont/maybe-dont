package gateway

import (
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/maybedont/maybe-dont/internal/config"
)

// AuditAIProvider contains AI provider metadata for audit logging.
// This is populated when AI validation is enabled and provides traceability
// for debugging and monitoring AI-powered validation.
type AuditAIProvider struct {
	Provider     string `json:"provider"`                // Provider name: "openai", "anthropic", "openai_compatible"
	Model        string `json:"model"`                   // Model identifier used for validation
	EndpointHost string `json:"endpoint_host"`           // API endpoint host (e.g., "api.openai.com")
	EndpointPath string `json:"endpoint_path,omitempty"` // API endpoint path (query params stripped for security)
}

// NewAuditAIProvider creates an AuditAIProvider from provider info.
// The AIProviderInfo already contains sanitized endpoint host and path
// (query params stripped for security, as they may contain secrets).
func NewAuditAIProvider(info AIProviderInfo) *AuditAIProvider {
	return &AuditAIProvider{
		Provider:     info.Provider,
		Model:        info.Model,
		EndpointHost: info.EndpointHost,
		EndpointPath: info.EndpointPath,
	}
}

// AuditEntry represents a single consolidated audit log entry for an MCP request (tool call,
// prompt get or resource read), CLI validation, or action validation
type AuditEntry struct {
	// Source identifies which validation path produced this entry: "mcp", "cli", or "action"
	Source string `json:"source,omitempty"`

	// Method is the MCP method for source "mcp" entries: tools/call,
	// prompts/get or resources/read. Empty for other sources.
	Method string `json:"method,omitempty"`

	// Temporal fields - all in RFC3339Nano format
	ValidationStarted string `json:"validation_started"` // When we received the tool call and began validation
	CreatedAt         string `json:"created_at"`         // When this audit entry was finalized and written

	// Tool is populated for MCP tool calls and action validations (nil for CLI validations).
	Tool *AuditToolInfo `json:"tool,omitempty"`

	// Prompt is populated for prompts/get. Prompts are audited but not
	// policy-checked.
	Prompt *AuditPromptInfo `json:"prompt,omitempty"`

	// Resource is populated for resources/read, of a resource or a resource
	// template. Resources are audited but not policy-checked.
	Resource *AuditResourceInfo `json:"resource,omitempty"`

	// CLI is populated for CLI command validations (nil for MCP tool calls and action validations).
	CLI *AuditCLIInfo `json:"cli,omitempty"`

	// Upstream request metadata (about the incoming request, not the tool call)
	UpstreamRequest UpstreamRequestInfo `json:"upstream_request"`

	// AI provider metadata (populated when AI validation is enabled)
	AI *AuditAIProvider `json:"ai,omitempty"`

	// Validation results
	RequestValidation  *AuditValidationInfo `json:"request_validation,omitempty"`
	ResponseValidation *AuditValidationInfo `json:"response_validation,omitempty"`

	// Actions
	RecommendedAction string `json:"recommended_action,omitempty"` // Omitted when fail-open prevents complete evaluation
	Action            string `json:"action"`                       // allow, deny or redact
	ActionReason      string `json:"action_reason,omitempty"`      // request_policy, response_policy, audit_mode, fail_open

	// DownstreamError is set when the gateway allowed a tool call, prompt get
	// or resource read but could not complete it. It holds a DownstreamErrorClass, never the error text, which
	// can carry downstream URLs, credentials or addresses.
	DownstreamError DownstreamErrorClass `json:"downstream_error,omitempty"`

	// Timing
	DurationMs     int64 `json:"duration_ms"`      // Total wall-clock time from validation_started to created_at
	TotalBlockedMs int64 `json:"total_blocked_ms"` // Time caller was blocked (validation + tool call)
}

// DownstreamErrorClass says why an allowed tool call did not complete.
type DownstreamErrorClass string

const (
	// DownstreamErrorValidation means request validation itself failed, so the
	// call was never sent downstream.
	DownstreamErrorValidation DownstreamErrorClass = "validation"
	// DownstreamErrorSessionExpired means the caller's gateway session was
	// missing or gone before the downstream could be reached.
	DownstreamErrorSessionExpired DownstreamErrorClass = "session_expired"
	// DownstreamErrorNotConnected means the gateway did not try to connect:
	// the downstream is not configured, or a pass-through downstream has not
	// been connected for this session yet.
	DownstreamErrorNotConnected DownstreamErrorClass = "not_connected"
	// DownstreamErrorConnect means the downstream server could not be
	// connected for the caller's session.
	DownstreamErrorConnect DownstreamErrorClass = "connect"
	// DownstreamErrorCall means the downstream was called and the call failed,
	// in transport or with a JSON-RPC error.
	DownstreamErrorCall DownstreamErrorClass = "call"
)

// AuditToolInfo contains tool identification and execution details.
// Populated for MCP tool calls, nil for CLI validations.
type AuditToolInfo struct {
	// Identity
	Name         string `json:"name"`
	Client       string `json:"client"`
	PrefixedName string `json:"prefixed_name"`

	// Execution details
	Params     map[string]interface{} `json:"params,omitempty"`
	CalledAt   string                 `json:"called_at,omitempty"`   // When downstream tool was invoked (omitted if denied)
	DurationMs *int64                 `json:"duration_ms,omitempty"` // Downstream call duration (omitted if denied)
}

// AuditPromptInfo identifies a prompts/get request.
type AuditPromptInfo struct {
	Name   string `json:"name"` // Prefixed prompt name, as the agent sent it
	Client string `json:"client"`
	// Arguments follow audit.include_argument_values like tool params: values
	// are replaced with "[redacted]" when it is false.
	Arguments map[string]interface{} `json:"arguments,omitempty"`
}

// AuditResourceInfo identifies a resources/read request.
type AuditResourceInfo struct {
	// URI is the prefixed URI as the agent sent it. When
	// audit.include_argument_values is false it is recorded without query
	// string, fragment or userinfo, where templated URIs carry tokens.
	URI    string `json:"uri"`
	Client string `json:"client"`
}

// AuditCLIInfo contains information about a CLI command validation.
// Populated for CLI validations, nil for MCP tool calls.
type AuditCLIInfo struct {
	Command          string         `json:"command"`
	Arguments        []string       `json:"arguments"`
	WorkingDirectory string         `json:"working_directory,omitempty"`
	ClientInfo       *CLIClientInfo `json:"client_info,omitempty"`
}

// UpstreamRequestInfo contains metadata about the incoming request
type UpstreamRequestInfo struct {
	RequestID  string `json:"id,omitempty"`
	ExternalID string `json:"external_id,omitempty"` // Caller-provided correlation ID (e.g., OpenHands action.id)
	ClientID   string `json:"client_id,omitempty"`   // Caller identifier for audit attribution (from X-Maybe-Dont-Client-ID header)
	SessionID  string `json:"session_id,omitempty"`
	ClientIP   string `json:"client_ip,omitempty"`
	UserAgent  string `json:"user_agent,omitempty"` // User-Agent header from incoming request
}

// AuditValidationInfo contains validation results for CEL and AI policies
type AuditValidationInfo struct {
	CEL *AuditRulesResult `json:"cel,omitempty"` // Deterministic CEL rule evaluation
	AI  *AuditAIResult    `json:"ai,omitempty"`  // AI-powered validation
}

// AuditRulesResult contains the result of deterministic rule evaluation
type AuditRulesResult struct {
	Action       string                 `json:"action"`                  // Final decision: "allow", "deny", or "redact"
	BlockedMs    int64                  `json:"blocked_ms"`              // Time this phase contributed to blocking
	EvaluationMs int64                  `json:"evaluation_ms"`           // Total wall-clock time for all rules to complete
	DecidingRule string                 `json:"deciding_rule,omitempty"` // Rule that caused the decision (omitted if none)
	Reason       string                 `json:"reason,omitempty"`        // Message from deciding rule
	Results      []AuditRulesRuleResult `json:"results"`                 // Per-rule results ordered by evaluation order
}

// AuditRulesRuleResult contains the result of a single deterministic rule
type AuditRulesRuleResult struct {
	Rule         string `json:"rule"`            // Rule name from definition
	Action       string `json:"action"`          // Rule's configured action: "allow", "deny", or "redact"
	Mode         string `json:"mode,omitempty"`  // Only present if "audit_only"
	Result       string `json:"result"`          // Effective decision: "allow", "deny", or "redact"
	EvaluationMs int64  `json:"evaluation_ms"`   // Time for this rule to complete
	Error        string `json:"error,omitempty"` // Only present when result is "error"
}

// AuditAIResult contains the result of AI policy evaluation with detailed timing
type AuditAIResult struct {
	Action       string              `json:"action"`                  // Final decision: "allow" or "deny"
	BlockedMs    int64               `json:"blocked_ms"`              // Time request was blocked waiting for decision
	EvaluationMs int64               `json:"evaluation_ms"`           // Total wall-clock time for all rules to complete
	DecidingRule string              `json:"deciding_rule,omitempty"` // Rule that caused the decision (omitted if none)
	Reason       string              `json:"reason,omitempty"`        // Message from deciding rule's AI response
	RequestID    string              `json:"request_id,omitempty"`    // Provider request ID for debugging/tracing
	Results      []AuditAIRuleResult `json:"results"`                 // Per-rule results ordered by completion time
}

// AuditAIRuleResult contains the result of a single AI rule evaluation
type AuditAIRuleResult struct {
	Rule         string `json:"rule"`            // Rule name from definition
	Action       string `json:"action"`          // Rule's configured action: "allow" or "deny"
	Mode         string `json:"mode,omitempty"`  // Only present if "audit_only"
	Result       string `json:"result"`          // What rule contributed: "allow", "deny", or "error"
	EvaluationMs int64  `json:"evaluation_ms"`   // Time for this rule to complete
	Error        string `json:"error,omitempty"` // Only present when result is "error"
}

// AuditContext is used to accumulate audit data through the request lifecycle
type AuditContext struct {
	entry           *AuditEntry
	validationStart time.Time

	// Async AI validation support
	requestAICompletion  <-chan AsyncCompletion // For async request AI validation
	responseAICompletion <-chan AsyncCompletion // For async response AI validation
}

// NewAuditContext creates a new audit context for an MCP tool call
func NewAuditContext(prefixedToolName, clientName, toolName, sessionID, clientIP, requestID string) *AuditContext {
	ac := newMCPAuditContext(mcp.MethodToolsCall, sessionID, clientIP, requestID)
	ac.entry.Tool = &AuditToolInfo{
		Name:         toolName,
		Client:       clientName,
		PrefixedName: prefixedToolName,
	}
	return ac
}

// NewPromptAuditContext creates an audit context for a prompts/get request.
// No policy checks prompts, so the action is allow with no recommendation;
// arguments must already follow audit.include_argument_values.
func NewPromptAuditContext(prefixedName, clientName string, arguments map[string]interface{}, sessionID string) *AuditContext {
	ac := newMCPAuditContext(mcp.MethodPromptsGet, sessionID, "", "")
	ac.entry.Prompt = &AuditPromptInfo{Name: prefixedName, Client: clientName, Arguments: arguments}
	ac.entry.Action = string(config.PolicyActionAllow)
	return ac
}

// NewResourceAuditContext creates an audit context for a resources/read
// request. No policy checks resources, so the action is allow with no
// recommendation; uri must already follow audit.include_argument_values.
func NewResourceAuditContext(uri, clientName, sessionID string) *AuditContext {
	ac := newMCPAuditContext(mcp.MethodResourcesRead, sessionID, "", "")
	ac.entry.Resource = &AuditResourceInfo{URI: uri, Client: clientName}
	ac.entry.Action = string(config.PolicyActionAllow)
	return ac
}

// newMCPAuditContext creates the parts of an audit context shared by every
// MCP method.
func newMCPAuditContext(method mcp.MCPMethod, sessionID, clientIP, requestID string) *AuditContext {
	now := time.Now().UTC()
	return &AuditContext{
		entry: &AuditEntry{
			Source:            "mcp",
			Method:            string(method),
			ValidationStarted: now.Format(time.RFC3339Nano),
			UpstreamRequest: UpstreamRequestInfo{
				RequestID: requestID,
				SessionID: sessionID,
				ClientIP:  clientIP,
			},
		},
		validationStart: now,
	}
}

// subject names what the entry is about, for debug logs: the prefixed tool
// or prompt name, or the resource URI without query string, fragment or
// userinfo, which can hold tokens and never belong in the gateway log.
func (ac *AuditContext) subject() string {
	switch {
	case ac.entry.Tool != nil:
		return ac.entry.Tool.PrefixedName
	case ac.entry.Prompt != nil:
		return ac.entry.Prompt.Name
	case ac.entry.Resource != nil:
		return redactResourceURI(ac.entry.Resource.URI)
	default:
		return ""
	}
}

// SetToolParams sets the tool call parameters
func (ac *AuditContext) SetToolParams(params map[string]interface{}) {
	ac.entry.Tool.Params = params
}

// SetUserAgent sets the User-Agent header from the incoming request
func (ac *AuditContext) SetUserAgent(userAgent string) {
	ac.entry.UpstreamRequest.UserAgent = userAgent
}

// SetAIProvider sets the AI provider metadata for the audit entry.
// This should be called when AI validation is enabled.
func (ac *AuditContext) SetAIProvider(provider *AuditAIProvider) {
	ac.entry.AI = provider
}

// SetToolCalledAt records when the downstream tool was invoked
func (ac *AuditContext) SetToolCalledAt() {
	ac.entry.Tool.CalledAt = time.Now().UTC().Format(time.RFC3339Nano)
}

// SetToolDuration sets the duration of the downstream tool call
func (ac *AuditContext) SetToolDuration(durationMs int64) {
	ac.entry.Tool.DurationMs = &durationMs
}

// SetRequestValidationRules sets deterministic CEL rules request validation result
func (ac *AuditContext) SetRequestValidationRules(rulesResult *AuditRulesResult) {
	if ac.entry.RequestValidation == nil {
		ac.entry.RequestValidation = &AuditValidationInfo{}
	}
	ac.entry.RequestValidation.CEL = rulesResult
}

// SetRequestValidationAI sets AI request validation result with detailed timing and per-rule results
func (ac *AuditContext) SetRequestValidationAI(aiResult *AuditAIResult) {
	if ac.entry.RequestValidation == nil {
		ac.entry.RequestValidation = &AuditValidationInfo{}
	}
	ac.entry.RequestValidation.AI = aiResult
}

// SetResponseValidationRules sets deterministic CEL rules response validation result
func (ac *AuditContext) SetResponseValidationRules(rulesResult *AuditRulesResult) {
	if ac.entry.ResponseValidation == nil {
		ac.entry.ResponseValidation = &AuditValidationInfo{}
	}
	ac.entry.ResponseValidation.CEL = rulesResult
}

// SetResponseValidationAI sets AI response validation result with detailed timing and per-rule results
func (ac *AuditContext) SetResponseValidationAI(aiResult *AuditAIResult) {
	if ac.entry.ResponseValidation == nil {
		ac.entry.ResponseValidation = &AuditValidationInfo{}
	}
	ac.entry.ResponseValidation.AI = aiResult
}

// SetActions sets the recommended and actual actions with an optional reason.
// The reason explains why the action was taken (request_policy, response_policy, audit_mode, fail_open).
// Pass empty ActionReason when action == recommended_action with no special circumstances.
func (ac *AuditContext) SetActions(recommended, actual string, reason ActionReason) {
	ac.entry.RecommendedAction = recommended
	ac.entry.Action = actual
	ac.entry.ActionReason = string(reason)
}

// SetDownstreamError records why an allowed tool call did not complete.
func (ac *AuditContext) SetDownstreamError(class DownstreamErrorClass) {
	ac.entry.DownstreamError = class
}

// SetTotalBlockedMs sets the cumulative time blocked (validation + tool call)
func (ac *AuditContext) SetTotalBlockedMs(totalBlockedMs int64) {
	ac.entry.TotalBlockedMs = totalBlockedMs
}

// SetRequestAIResultsAsync registers a completion channel for async request AI validation.
// The channel will be read during FinalizeAsync to get the final AI results.
func (ac *AuditContext) SetRequestAIResultsAsync(completion <-chan AsyncCompletion) {
	ac.requestAICompletion = completion
}

// SetResponseAIResultsAsync registers a completion channel for async response AI validation.
// The channel will be read during FinalizeAsync to get the final AI results.
func (ac *AuditContext) SetResponseAIResultsAsync(completion <-chan AsyncCompletion) {
	ac.responseAICompletion = completion
}

// HasAsyncWork returns true if there are any pending async completions to wait for.
func (ac *AuditContext) HasAsyncWork() bool {
	return ac.requestAICompletion != nil || ac.responseAICompletion != nil
}

// Finalize calculates duration and sets created_at timestamp.
// This should only be called when there is no async work pending.
// For async workflows, use FinalizeAsync instead.
func (ac *AuditContext) Finalize() *AuditEntry {
	now := time.Now().UTC()
	ac.entry.CreatedAt = now.Format(time.RFC3339Nano)
	ac.entry.DurationMs = now.Sub(ac.validationStart).Milliseconds()
	return ac.entry
}

// FinalizeAsync waits for all async AI results before finalizing the audit entry.
// This should be called in a goroutine to avoid blocking the response.
// It waits for both request and response AI completions if they are registered,
// then calculates the final duration and returns the completed entry.
func (ac *AuditContext) FinalizeAsync() *AuditEntry {
	lateAuditOnlyDeny := false

	// Wait for async request AI results
	if ac.requestAICompletion != nil {
		completion := <-ac.requestAICompletion
		if completion.AIDetails != nil {
			ac.SetRequestValidationAI(completion.AIDetails)
			lateAuditOnlyDeny = lateAuditOnlyDeny || hasAuditOnlyDeny(completion.AIDetails)
		}
	}

	// Wait for async response AI results
	if ac.responseAICompletion != nil {
		completion := <-ac.responseAICompletion
		if completion.AIDetails != nil {
			ac.SetResponseValidationAI(completion.AIDetails)
			lateAuditOnlyDeny = lateAuditOnlyDeny || hasAuditOnlyDeny(completion.AIDetails)
		}
	}

	// audit_only AI rules that finish after the response is sent never set
	// AuditModeBypass, so the actions were set as a plain allow. This entry
	// isn't written until they finish, so record the deny they would have
	// made. Any other outcome (deny, redact, fail_open, audit_mode, or no
	// recommendation after a validation error) is kept.
	plainAllow := ac.entry.Action == string(config.PolicyActionAllow) && ac.entry.ActionReason == "" &&
		ac.entry.RecommendedAction == string(config.PolicyActionAllow)
	if lateAuditOnlyDeny && plainAllow {
		ac.entry.RecommendedAction = string(config.PolicyActionDeny)
		ac.entry.ActionReason = string(ActionReasonAuditMode)
	}

	// Finalize with the updated results
	return ac.Finalize()
}

// hasAuditOnlyDeny reports whether an audit_only AI rule returned deny.
func hasAuditOnlyDeny(details *AuditAIResult) bool {
	for _, r := range details.Results {
		if r.Mode == string(config.PolicyModeAuditOnly) && r.Result == string(config.PolicyActionDeny) {
			return true
		}
	}
	return false
}

// Entry returns the current audit entry (for inspection)
func (ac *AuditContext) Entry() *AuditEntry {
	return ac.entry
}

// Deprecated: use SetToolDuration instead.
func (ac *AuditContext) SetRequestDuration(durationMs int64) {
	ac.SetToolDuration(durationMs)
}
