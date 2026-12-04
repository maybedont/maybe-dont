package gateway

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/maybedont/maybe-dont/internal/config"
	"go.uber.org/zap"
	"golang.org/x/sync/singleflight"
)

// PolicyDeniedError represents a policy denial error with structured data
type PolicyDeniedError struct {
	Message string                 `json:"message"`
	Data    map[string]interface{} `json:"data"`
}

// Error implements the error interface
func (e *PolicyDeniedError) Error() string {
	return e.Message
}

// SessionExpiredError indicates that the session is no longer valid and needs to be re-established.
// This error provides clear guidance to AI agents on how to recover.
type SessionExpiredError struct {
	SessionID string
	Reason    string
}

// Error implements the error interface
func (e *SessionExpiredError) Error() string {
	return fmt.Sprintf("Session expired: %s. To recover, call the 'maybedont__discover_tools' tool to re-establish your connection to downstream MCP servers. This will create a new session and rediscover available tools.", e.Reason)
}

// IsSessionExpiredError checks if an error is a SessionExpiredError
func IsSessionExpiredError(err error) bool {
	var expired *SessionExpiredError
	return errors.As(err, &expired)
}

// Gateway represents an MCP security gateway instance
type Gateway struct {
	logger        *config.SessionLogger
	auditWriter   AuditWriter
	config        *config.Config
	version       string
	server        *server.MCPServer
	clientManager *ClientManager
	mu            sync.RWMutex
	stopChan      chan struct{}
	// Validation chain for request processing
	validationChain *ToolValidationChain
	// CEL policy engine
	policyEngine *CELPolicyEngine
	// AI policy engine
	aiPolicyEngine *AIPolicyEngine
	// AI provider info for audit logging (populated when AI validation is enabled)
	aiProviderInfo *AuditAIProvider
	// Response validation chain
	responseValidationChain *ResponseValidationChain
	// CEL response policy engine
	responsePolicyEngine *CELResponsePolicyEngine
	// AI response policy engine
	aiResponsePolicyEngine *AIResponsePolicyEngine
	// Native tools handler
	nativeToolsHandler *NativeToolsHandler
	// Trusted proxy checker for extracting client IPs
	trustedProxyChecker *TrustedProxyChecker
	// Caller authentication config (loaded once at startup)
	callerAuthConfig *CallerAuthConfig
	// WaitGroup for tracking pending async audit writes
	pendingAuditWrites sync.WaitGroup
	// Singleflight group for deduplicating concurrent lazy discovery requests per session
	lazyDiscoveryGroup singleflight.Group
	// Singleflight group for deduplicating concurrent maybedont__discover_tools calls
	discoverToolsGroup singleflight.Group
	// Singleflight group for deduplicating concurrent on-demand connects of one
	// downstream client in one session (see getOrConnectSessionClient)
	sessionConnectGroup singleflight.Group
}

// New creates a new gateway instance.
// logDir: the resolved log directory for audit log file output.
func New(ctx context.Context, cfg *config.Config, logger *config.SessionLogger, version string, logDir string) (*Gateway, error) {
	// Create audit writer with rotation and filtering support
	auditPath := cfg.Audit.Path
	if auditPath == "" {
		auditPath = "maybedont-audit.log"
	}
	auditWriter, err := NewJSONLAuditWriter(auditPath, logDir, cfg.Audit.Rotation, cfg.Audit.Filter)
	if err != nil {
		return nil, fmt.Errorf("failed to create audit writer: %w", err)
	}

	// Initialize policy engines
	var policyEngine *CELPolicyEngine
	var aiPolicyEngine *AIPolicyEngine
	var aiProviderInfo *AuditAIProvider

	// Initialize CEL request policy engine only if enabled
	if cfg.RequestValidation.CEL.Enabled {
		celMode := cfg.RequestValidation.CEL.Mode
		logger.Info(ctx, "Initializing CEL request policy engine", zap.String("mode", string(celMode)))
		policyEngine, err = NewCELPolicyEngine(ctx, logger)
		if err != nil {
			return nil, fmt.Errorf("failed to create CEL request policy engine: %w", err)
		}

		// Load policies from configuration with the resolved mode
		if err := policyEngine.LoadPolicies(cfg.RequestValidation.CEL.Rules, celMode); err != nil {
			return nil, fmt.Errorf("failed to load CEL request policies: %w", err)
		}
	} else {
		logger.Info(ctx, "CEL request policy validation is disabled")
	}

	// Initialize AI request policy engine only if enabled
	if cfg.RequestValidation.AI.Enabled {
		aiMode := cfg.RequestValidation.AI.Mode
		logger.Info(ctx, "Initializing AI request policy engine", zap.String("mode", string(aiMode)))
		aiPolicyEngine = &AIPolicyEngine{
			cfg:                 cfg,
			maxRuleEvaluationMs: cfg.Validation.MaxRuleEvaluationMs,
		}

		// Create AI request policy engine
		err = InitAIPolicyEngine(logger, aiPolicyEngine)
		if err != nil {
			return nil, fmt.Errorf("failed to init AI request policy engine: %w", err)
		}

		// Capture AI provider info for audit logging (shared by both request and response validation)
		aiProviderInfo = NewAuditAIProvider(aiPolicyEngine.providerClient.ProviderInfo())

		// Load policies from configuration with the resolved mode
		if err := aiPolicyEngine.LoadPolicies(cfg.RequestValidation.AI.Rules, aiMode); err != nil {
			return nil, fmt.Errorf("failed to load AI request policies: %w", err)
		}
	} else {
		logger.Info(ctx, "AI request policy validation is disabled")
	}

	// Initialize response validation engines
	var responsePolicyEngine *CELResponsePolicyEngine
	var aiResponsePolicyEngine *AIResponsePolicyEngine

	// Initialize CEL response policy engine only if enabled
	if cfg.ResponseValidation.CEL.Enabled {
		celResponseMode := cfg.ResponseValidation.CEL.Mode
		logger.Info(ctx, "Initializing CEL response policy engine", zap.String("mode", string(celResponseMode)))
		responsePolicyEngine, err = NewCELResponsePolicyEngine(ctx, logger)
		if err != nil {
			return nil, fmt.Errorf("failed to create CEL response policy engine: %w", err)
		}

		// Load policies from configuration with the resolved mode
		if err := responsePolicyEngine.LoadPolicies(cfg.ResponseValidation.CEL.Rules, celResponseMode); err != nil {
			return nil, fmt.Errorf("failed to load CEL response policies: %w", err)
		}
	} else {
		logger.Info(ctx, "CEL response validation is disabled")
	}

	// Initialize AI response policy engine only if enabled
	if cfg.ResponseValidation.AI.Enabled {
		aiResponseMode := cfg.ResponseValidation.AI.Mode
		logger.Info(ctx, "Initializing AI response policy engine", zap.String("mode", string(aiResponseMode)))
		aiResponsePolicyEngine = &AIResponsePolicyEngine{
			cfg:                 cfg,
			maxRuleEvaluationMs: cfg.Validation.MaxRuleEvaluationMs,
		}

		// Create AI response policy engine
		err = InitAIResponsePolicyEngine(ctx, logger, aiResponsePolicyEngine)
		if err != nil {
			return nil, fmt.Errorf("failed to init AI response policy engine: %w", err)
		}

		// Capture AI provider info for audit logging if not already captured by request validation
		// (request and response share the same AI config)
		if aiProviderInfo == nil {
			aiProviderInfo = NewAuditAIProvider(aiResponsePolicyEngine.providerClient.ProviderInfo())
		}

		// Load policies from configuration with the resolved mode
		if err := aiResponsePolicyEngine.LoadPolicies(cfg.ResponseValidation.AI.Rules, aiResponseMode); err != nil {
			return nil, fmt.Errorf("failed to load AI response policies: %w", err)
		}
	} else {
		logger.Info(ctx, "AI response validation is disabled")
	}

	// Create client manager with configured session timeout
	sessionTimeout := DefaultSessionTimeout
	if cfg.Server.SessionTimeoutMinutes > 0 {
		sessionTimeout = time.Duration(cfg.Server.SessionTimeoutMinutes) * time.Minute
	}
	logger.Info(ctx, "Session timeout configured", zap.Duration("timeout", sessionTimeout))
	clientManager := NewClientManagerWithTimeout(ctx, logger, sessionTimeout)

	// Create native tools handler with the resolved audit log path
	auditLogPath := config.ResolveAuditLogPath(cfg, logDir)
	nativeToolsHandler := NewNativeToolsHandler(cfg, logger, auditLogPath)

	// Wire up the client config provider for native tools
	nativeToolsHandler.SetClientConfigProvider(clientManager)

	// Create trusted proxy checker for client IP extraction
	trustedProxyChecker := NewTrustedProxyChecker(cfg.Server.TrustedProxies)
	if trustedProxyChecker.TrustAll() {
		logger.Debug(ctx, "Trusted proxy checker configured to trust all proxies (default)")
	} else {
		logger.Info(ctx, "Trusted proxy checker configured with specific trusted proxies",
			zap.Int("count", len(cfg.Server.TrustedProxies)))
	}

	// Load and validate caller auth config (fail fast on invalid patterns)
	callerAuthConfig, err := LoadCallerAuthConfig()
	if err != nil {
		return nil, fmt.Errorf("invalid caller auth configuration: %w", err)
	}

	return &Gateway{
		logger:                 logger,
		auditWriter:            auditWriter,
		config:                 cfg,
		version:                version,
		stopChan:               make(chan struct{}),
		clientManager:          clientManager,
		policyEngine:           policyEngine,
		aiPolicyEngine:         aiPolicyEngine,
		aiProviderInfo:         aiProviderInfo,
		responsePolicyEngine:   responsePolicyEngine,
		aiResponsePolicyEngine: aiResponsePolicyEngine,
		nativeToolsHandler:     nativeToolsHandler,
		trustedProxyChecker:    trustedProxyChecker,
		callerAuthConfig:       callerAuthConfig,
	}, nil
}

// Start initializes and starts the gateway
func (g *Gateway) Start(ctx context.Context) error {
	g.mu.Lock()
	defer g.mu.Unlock()

	if len(g.config.DownstreamMCPServers) == 0 {
		g.logger.Info(ctx, "No downstream MCP servers configured — gateway will serve native tools and CLI validation only")
	}

	// Initialize validation chain with policy handlers.
	// Audit logging is handled centrally in HandleToolCall.
	var handlers []ToolValidationHandler

	// Add CEL validation handler if engine was created (mode is enabled or audit_only)
	if g.policyEngine != nil {
		g.logger.Info(ctx, "Adding CEL validation handler to chain")
		handlers = append(handlers, NewToolCELValidationHandler(g.logger, g.policyEngine))
	}

	// Add AI validation handler if engine was created (mode is enabled or audit_only)
	if g.aiPolicyEngine != nil {
		g.logger.Info(ctx, "Adding AI validation handler to chain")
		handlers = append(handlers, NewToolAIValidationHandler(g.logger, g.aiPolicyEngine))
	}

	g.validationChain = NewToolValidationChain(handlers...)

	// Initialize response validation chain.
	// Audit logging is handled centrally in HandleToolCall.
	var responseHandlers []ResponseValidationHandler

	// Add CEL response validation handler if engine was created (mode is enabled or audit_only)
	if g.responsePolicyEngine != nil {
		g.logger.Info(ctx, "Adding CEL response validation handler to chain")
		responseHandlers = append(responseHandlers, NewResponseCELValidationHandler(g.logger, g.responsePolicyEngine))
	}

	// Add AI response validation handler if engine was created (mode is enabled or audit_only)
	if g.aiResponsePolicyEngine != nil {
		g.logger.Info(ctx, "Adding AI response validation handler to chain")
		responseHandlers = append(responseHandlers, NewResponseAIValidationHandler(g.logger, g.aiResponsePolicyEngine))
	}

	g.responseValidationChain = NewResponseValidationChain(g.logger, responseHandlers...)

	// Initialize all configured clients
	if err := g.clientManager.InitializeClients(ctx, g.config.DownstreamMCPServers); err != nil {
		g.logger.Error(ctx, "Some clients failed to initialize", zap.Error(err))
		// Continue startup even if some clients failed to initialize
	}

	// Initialize server based on server type
	if err := g.initServer(ctx); err != nil {
		return fmt.Errorf("failed to initialize server: %w", err)
	}

	// Wire up the tools provider now that the server is initialized
	g.nativeToolsHandler.SetToolsProvider(g)

	// Wire up the session provider for native tools
	g.nativeToolsHandler.SetSessionProvider(g.clientManager)

	// Wire up the discovery provider for native tools (pass-through discovery)
	g.nativeToolsHandler.SetDiscoveryProvider(g)

	return nil
}

// ListRegisteredTools returns the names of all registered tools on the MCP server
func (g *Gateway) ListRegisteredTools() []string {
	if g.server == nil {
		return nil
	}
	tools := g.server.ListTools()
	names := make([]string, 0, len(tools))
	for name := range tools {
		names = append(names, name)
	}
	return names
}

// Stop gracefully shuts down the gateway
func (g *Gateway) Stop(ctx context.Context) error {
	g.mu.Lock()
	defer g.mu.Unlock()

	// Close the stop channel to signal shutdown
	close(g.stopChan)

	// Close all session clients
	if g.clientManager != nil {
		if err := g.clientManager.Close(ctx); err != nil {
			g.logger.Error(ctx, "Error closing clients", zap.Error(err))
		}
	}

	// Wait for AI engine async goroutines to finish collecting audit results
	if g.aiPolicyEngine != nil {
		g.aiPolicyEngine.WaitForAsync()
	}
	if g.aiResponsePolicyEngine != nil {
		g.aiResponsePolicyEngine.WaitForAsync()
	}

	// Wait for pending async audit writes to complete before closing the writer
	g.logger.Debug(ctx, "Waiting for pending async audit writes to complete")
	g.pendingAuditWrites.Wait()

	// Close the audit writer
	if g.auditWriter != nil {
		if err := g.auditWriter.Close(); err != nil {
			g.logger.Error(ctx, "Error closing audit writer", zap.Error(err))
		}
	}

	return nil
}

// HandleToolCall tool handler function
func (g *Gateway) HandleToolCall(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	// Enrich context with session_id for logging (request_id is already set by middleware)
	// This must happen before any tool handling so all log messages have session context
	sessionID, hasSession := GetSessionIDFromContext(ctx)
	ctx = WithSessionID(ctx, sessionID)

	// Check if this is a native gateway tool (not audited)
	if IsNativeTool(req.Params.Name) {
		g.logger.Debug(ctx, "Routing to native tool handler", zap.String("tool", req.Params.Name))
		return g.nativeToolsHandler.HandleToolCall(ctx, req)
	}

	// Get client IP, user agent, and request ID for audit logging
	clientIP, _ := GetClientIP(ctx)
	userAgent, _ := GetUserAgent(ctx)
	requestID, _ := GetRequestID(ctx)

	// Parse the prefixed tool name early to populate audit context
	clientName, originalToolName, parseErr := ParsePrefixedName(req.Params.Name)
	if parseErr != nil {
		// Can't create proper audit context without tool info, skip audit
		return nil, fmt.Errorf("invalid tool name format: %w", parseErr)
	}

	// Create audit context
	audit := NewAuditContext(req.Params.Name, clientName, originalToolName, sessionID, clientIP, requestID)

	// Set User-Agent header
	audit.SetUserAgent(userAgent)

	// Set AI provider info if AI validation is enabled
	if g.aiProviderInfo != nil {
		audit.SetAIProvider(g.aiProviderInfo)
	}

	// Set request params (convert to map for audit), filtered by include_argument_values config
	if params, ok := req.Params.Arguments.(map[string]interface{}); ok {
		if g.config.Audit.ShouldIncludeArgumentValues() {
			audit.SetToolParams(params)
		} else {
			audit.SetToolParams(redactToolParams(params))
		}
	}

	// Create blocking budget for cumulative blocking time tracking
	// Uses max_blocking_ms from global validation config (applies to all validation phases)
	maxBlockingMs := int64(g.config.Validation.MaxBlockingMs)
	blockingBudget := NewBlockingBudget(maxBlockingMs)

	// Create context with blocking budget for validation handlers
	validationCtx := WithBlockingBudget(ctx, blockingBudget)

	// The entry for this call is written on every return from here on,
	// including a call that passes policy but fails before or at the
	// downstream, so each call writes exactly one entry and still collects
	// any audit_only AI results through FinalizeAsync.
	defer func() {
		// Total blocked time = validation blocking + tool call duration
		toolDuration := int64(0)
		if audit.Entry().Tool.DurationMs != nil {
			toolDuration = *audit.Entry().Tool.DurationMs
		}
		audit.SetTotalBlockedMs(blockingBudget.TotalBlockedMs() + toolDuration)
		g.writeAuditEntry(ctx, audit)
	}()

	// Validate request through the chain (timing is captured per-policy)
	g.logger.Debug(ctx, "Starting tool call validation",
		zap.String("session_id", sessionID),
		zap.String("tool", req.Params.Name),
		zap.String("client", clientName),
	)
	validationResults, validationErr := g.ValidateToolCall(validationCtx, req)

	// Extract validation results by policy type and populate audit context.
	// On a chain error these are the results of the handlers that succeeded.
	g.populateRequestValidationAudit(audit, validationResults)

	// Determine if validation passed
	if validationResults.DenyCount > 0 {
		validationResults.Allowed = false
		if validationResults.DenyCount == 1 {
			validationResults.Message = "Maybe Don't, a policy failed."
		} else {
			validationResults.Message = fmt.Sprintf("Maybe Don't, %d policies failed.", validationResults.DenyCount)
		}
	} else {
		validationResults.Allowed = true
		validationResults.Message = "All policies passed, maybe do."
	}

	if !validationResults.Allowed {
		audit.SetActions(string(config.PolicyActionDeny), string(config.PolicyActionDeny), ActionReasonRequestPolicy)
	} else {
		audit.SetActions(deriveAllowedAuditActions(validationResults, nil))
	}

	if validationErr != nil {
		// The call is never sent downstream. If a handler that succeeded
		// denied it, that is a plain request deny. Otherwise policy allowed
		// it, but evaluation didn't complete, so there is no recommendation,
		// and downstream_error says why the call stopped.
		if validationResults.Allowed {
			_, action, reason := deriveAllowedAuditActions(validationResults, nil)
			audit.SetActions("", action, reason)
			audit.SetDownstreamError(DownstreamErrorValidation)
		}
		return nil, fmt.Errorf("request validation failed: %v", validationErr)
	}

	if !validationResults.Allowed {
		g.logger.Info(ctx, "Tool call denied by request validation",
			zap.String("session_id", sessionID),
			zap.String("tool", req.Params.Name),
			zap.String("client", clientName),
			zap.Int("deny_count", validationResults.DenyCount),
			zap.Strings("denying_rules", validationResults.DenyingRuleNames()),
			zap.String("message", validationResults.Message),
		)

		errorMessage, errorData := g.buildPolicyDeniedError(&validationResults, req.Params.Name)
		return nil, &PolicyDeniedError{
			Message: errorMessage,
			Data:    errorData,
		}
	}

	clientInfo, err := g.auditedSessionClient(ctx, audit, sessionID, hasSession, clientName)
	if err != nil {
		return nil, err
	}

	// Create a new request with the original tool name
	originalReq := req
	originalReq.Params.Name = originalToolName

	// Call the tool on the appropriate client with timing
	toolCallStart := time.Now()
	result, err := clientInfo.Client.CallTool(ctx, originalReq)
	audit.SetToolDuration(time.Since(toolCallStart).Milliseconds())

	if err != nil {
		audit.SetDownstreamError(DownstreamErrorCall)
		return nil, g.downstreamCallError(ctx, sessionID, clientName, clientInfo.Config, "tools/call", fmt.Errorf("tool call failed: %w", err))
	}

	// Validate response through the response validation chain (timing is captured per-policy)
	// Use validationCtx to share the blocking budget with response validation
	// Skip validation for empty responses — there is nothing for the AI to evaluate.
	// Guard condition mirrored in TestResponseValidationSkipsEmptyContent (response_validation_test.go)
	// responseOutcome stays nil when response validation doesn't run.
	var responseOutcome *ResponseValidationResults
	if g.responseValidationChain != nil && len(result.Content) > 0 {
		g.logger.Debug(ctx, "Starting response validation",
			zap.String("session_id", sessionID),
			zap.String("tool", req.Params.Name),
			zap.String("client", clientName),
		)
		responseValidationResults, respErr := g.responseValidationChain.Handle(validationCtx, req, result)
		responseOutcome = &responseValidationResults

		if respErr != nil {
			g.logger.Error(ctx, "Response validation error",
				zap.String("session_id", sessionID),
				zap.String("tool", req.Params.Name),
				zap.String("client", clientName),
				zap.Error(respErr))
			// Continue even if response validation has errors; the response
			// goes through unvalidated, which is a fail-open.
			if responseValidationResults.Allowed {
				responseValidationResults.FailedOpen = true
			}
		}

		// Populate response validation audit
		g.populateResponseValidationAudit(audit, responseValidationResults)

		// If response validation denied the response
		if !responseValidationResults.Allowed {
			audit.SetActions(string(config.PolicyActionDeny), string(config.PolicyActionDeny), ActionReasonResponsePolicy)

			g.logger.Info(ctx, "Tool call denied by response validation",
				zap.String("session_id", sessionID),
				zap.String("tool", req.Params.Name),
				zap.String("client", clientName),
				zap.Int("deny_count", responseValidationResults.DenyCount()),
				zap.Strings("denying_rules", responseValidationResults.DenyingRuleNames()),
				zap.String("message", responseValidationResults.Message),
			)

			errorMessage := g.buildResponseDeniedError(&responseValidationResults, req.Params.Name)
			return nil, &PolicyDeniedError{
				Message: errorMessage,
				Data: map[string]interface{}{
					"tool_name":    req.Params.Name,
					"denied_count": responseValidationResults.DenyCount(),
					"phase":        "response",
				},
			}
		}

		// If response was redacted, update the result
		if responseValidationResults.RedactedContent != nil {
			if len(result.Content) > 0 {
				for i := range result.Content {
					if textContent, ok := result.Content[i].(mcp.TextContent); ok {
						textContent.Text = *responseValidationResults.RedactedContent
						result.Content[i] = textContent
						break
					}
				}
			}
		}

		// Add response validation summary to metadata
		if result.Meta == nil {
			result.Meta = &mcp.Meta{}
		}
		if result.Meta.AdditionalFields == nil {
			result.Meta.AdditionalFields = make(map[string]interface{})
		}
		responseValidationSummary := make(map[string]string)
		for _, v := range responseValidationResults.Results {
			if v.PolicyType != "audit" {
				if v.Action != config.PolicyActionDeny {
					responseValidationSummary[v.PolicyName] = "passed"
				} else {
					responseValidationSummary[v.PolicyName] = "failed"
				}
			}
		}
		result.Meta.AdditionalFields["response_validation_summary"] = responseValidationSummary
	} else if g.responseValidationChain != nil {
		g.logger.Debug(ctx, "Skipping response validation for empty response",
			zap.String("session_id", sessionID),
			zap.String("tool", req.Params.Name),
			zap.String("client", clientName),
		)
	}

	// Add validation summary to the result metadata
	if result.Meta == nil {
		result.Meta = &mcp.Meta{}
	}
	if result.Meta.AdditionalFields == nil {
		result.Meta.AdditionalFields = make(map[string]interface{})
	}
	validationSummary := make(map[string]string)
	for _, v := range validationResults.Results {
		if v.PolicyType != "audit" {
			if v.Action == config.PolicyActionAllow {
				validationSummary[v.PolicyName] = "passed"
			} else {
				validationSummary[v.PolicyName] = "failed"
			}
		}
	}
	result.Meta.AdditionalFields["validation_summary"] = validationSummary

	// Success - the deferred write records the outcome of both phases
	audit.SetActions(deriveAllowedAuditActions(validationResults, responseOutcome))

	return result, nil
}

// writeAuditEntry finalizes and writes audit, the one write path for every
// MCP method. When audit_only AI validation is still running it writes from a
// goroutine once those results arrive, tracked for graceful shutdown.
func (g *Gateway) writeAuditEntry(ctx context.Context, audit *AuditContext) {
	subject := audit.subject()
	hasAsyncWork := audit.HasAsyncWork()
	g.logger.Debug(ctx, "Audit log write decision",
		zap.Bool("has_async_work", hasAsyncWork),
		zap.String("subject", subject),
	)

	if !hasAsyncWork {
		if _, err := g.auditWriter.Write(audit.Finalize()); err != nil {
			g.logger.Error(ctx, "Failed to write audit log", zap.Error(err))
		}
		return
	}

	g.pendingAuditWrites.Add(1)
	// The request context may be cancelled by the time the AI results
	// arrive, so the async logs carry request_id and session_id on a fresh one.
	asyncCtx := context.WithValue(context.Background(), config.RequestIDKey, audit.Entry().UpstreamRequest.RequestID)
	asyncCtx = context.WithValue(asyncCtx, config.SessionIDKey, audit.Entry().UpstreamRequest.SessionID)
	go func() {
		defer g.pendingAuditWrites.Done()
		g.logger.Debug(asyncCtx, "Starting async audit log finalization", zap.String("subject", subject))
		written, err := g.auditWriter.Write(audit.FinalizeAsync())
		if err != nil {
			g.logger.Error(asyncCtx, "Failed to write audit log (async)", zap.Error(err))
			return
		}
		g.logger.Debug(asyncCtx, "Async audit log write completed",
			zap.Bool("written", written),
			zap.String("subject", subject),
		)
	}()
}

// auditedSessionClient returns the caller's session client for clientName.
// When it can't, it records on audit why the call never reached the
// downstream. Every error it returns is safe for the agent and says what
// failed, session expiry included, so callers pass it through unwrapped.
func (g *Gateway) auditedSessionClient(ctx context.Context, audit *AuditContext, sessionID string, hasSession bool, clientName string) (*SessionClientInfo, error) {
	if !hasSession {
		audit.SetDownstreamError(DownstreamErrorSessionExpired)
		return nil, &SessionExpiredError{
			SessionID: "",
			Reason:    "no session established",
		}
	}
	clientInfo, err := g.getOrConnectSessionClient(ctx, sessionID, clientName)
	if err != nil {
		audit.SetDownstreamError(sessionClientErrorClass(err))
		return nil, err
	}
	return clientInfo, nil
}

// sessionClientErrorClass classifies an error from getOrConnectSessionClient.
// Anything other than an expired session or a downstream the gateway did not
// try to connect is a failed connect attempt.
func sessionClientErrorClass(err error) DownstreamErrorClass {
	var notConnected *DownstreamNotConnectedError
	switch {
	case IsSessionExpiredError(err):
		return DownstreamErrorSessionExpired
	case errors.As(err, &notConnected):
		return DownstreamErrorNotConnected
	default:
		return DownstreamErrorConnect
	}
}

// deriveAllowedAuditActions returns the top-level recommended_action, action and
// action_reason for a tool call that neither phase denied. response is nil when
// response validation did not run.
//
// A redact is what the agent got, so it decides the action and the reason.
// Otherwise fail_open outranks audit_mode in either phase, as in
// DeriveAuditActionReason. The recommendation is what full enforcement would
// have done: unknown after a fail-open, deny for an audit_only request deny,
// then the response phase's most restrictive recommendation.
func deriveAllowedAuditActions(request ValidationResults, response *ResponseValidationResults) (recommended, action string, reason ActionReason) {
	var resp ResponseValidationResults
	if response != nil {
		resp = *response
	}
	redacted := resp.RedactedContent != nil
	failedOpen := request.FailedOpen || resp.FailedOpen
	auditModeBypass := request.AuditModeBypass || resp.AuditModeBypass

	switch {
	case failedOpen:
		recommended = "" // Unknown - omit from audit log
	case request.AuditModeBypass:
		recommended = string(request.RecommendedAction)
	case redacted:
		// An audit_only response deny outranks the redact that was applied.
		recommended = string(moreRestrictiveAction(config.PolicyActionRedact, resp.RecommendedAction))
	case resp.AuditModeBypass:
		recommended = string(resp.RecommendedAction)
	default:
		recommended = string(config.PolicyActionAllow)
	}

	action = string(config.PolicyActionAllow)
	switch {
	case redacted:
		action = string(config.PolicyActionRedact)
		reason = ActionReasonResponsePolicy
	case failedOpen:
		reason = ActionReasonFailOpen
	case auditModeBypass:
		reason = ActionReasonAuditMode
	}
	return recommended, action, reason
}

// populateRequestValidationAudit extracts validation results by policy type and populates audit context
func (g *Gateway) populateRequestValidationAudit(audit *AuditContext, results ValidationResults) {
	if len(results.Results) == 0 && results.RulesDetails == nil && results.AIDetails == nil && results.AsyncCompletion == nil {
		return
	}

	// Set rules details if present (deterministic rule evaluation results)
	if results.RulesDetails != nil {
		audit.SetRequestValidationRules(results.RulesDetails)
	}

	// Set AI details if present (for synchronous completion)
	if results.AIDetails != nil {
		audit.SetRequestValidationAI(results.AIDetails)
	}

	// Register async completion channel if present (for audit_only policies still running)
	if results.AsyncCompletion != nil {
		// Create a context with request_id and session_id for logging (we don't have the original ctx here)
		logCtx := context.WithValue(context.Background(), config.RequestIDKey, audit.Entry().UpstreamRequest.RequestID)
		logCtx = context.WithValue(logCtx, config.SessionIDKey, audit.Entry().UpstreamRequest.SessionID)
		g.logger.Debug(logCtx, "Registering async request AI completion channel",
			zap.String("tool", audit.Entry().Tool.PrefixedName),
		)
		audit.SetRequestAIResultsAsync(results.AsyncCompletion)
	}
}

// populateResponseValidationAudit extracts response validation results by policy type
func (g *Gateway) populateResponseValidationAudit(audit *AuditContext, results ResponseValidationResults) {
	if len(results.Results) == 0 && results.RulesDetails == nil && results.AIDetails == nil && results.AsyncCompletion == nil {
		return
	}

	// Set rules details if present (deterministic rule evaluation results)
	if results.RulesDetails != nil {
		audit.SetResponseValidationRules(results.RulesDetails)
	}

	// Set AI details if present (for synchronous completion)
	if results.AIDetails != nil {
		audit.SetResponseValidationAI(results.AIDetails)
	}

	// Register async completion channel if present (for audit_only policies still running)
	if results.AsyncCompletion != nil {
		// Create a context with request_id and session_id for logging (we don't have the original ctx here)
		logCtx := context.WithValue(context.Background(), config.RequestIDKey, audit.Entry().UpstreamRequest.RequestID)
		logCtx = context.WithValue(logCtx, config.SessionIDKey, audit.Entry().UpstreamRequest.SessionID)
		g.logger.Debug(logCtx, "Registering async response AI completion channel",
			zap.String("tool", audit.Entry().Tool.PrefixedName),
		)
		audit.SetResponseAIResultsAsync(results.AsyncCompletion)
	}
}

// buildPolicyDeniedError creates an AI-friendly error message and structured data for request policy failures.
// The message is designed to help AI agents understand why the request was denied and suggest alternatives.
func (g *Gateway) buildPolicyDeniedError(validationResults *ValidationResults, toolName string) (string, map[string]interface{}) {
	var deniedPolicies []string
	var deniedMessages []string

	for _, result := range validationResults.Results {
		if result.Action == config.PolicyActionDeny && result.PolicyType != "audit" {
			deniedPolicies = append(deniedPolicies, result.PolicyName)
			if result.Message != "" {
				deniedMessages = append(deniedMessages, result.Message)
			}
		}
	}

	// Build AI-friendly error message with guidance
	var errorMessage string
	if len(deniedPolicies) > 0 {
		if len(deniedPolicies) == 1 {
			if len(deniedMessages) > 0 {
				errorMessage = fmt.Sprintf("Request denied by policy '%s': %s", deniedPolicies[0], deniedMessages[0])
			} else {
				errorMessage = fmt.Sprintf("Request denied by policy '%s'", deniedPolicies[0])
			}
		} else {
			errorMessage = fmt.Sprintf("Request denied by %d policies:", len(deniedPolicies))
			for i, policyName := range deniedPolicies {
				if i < len(deniedMessages) && deniedMessages[i] != "" {
					errorMessage += fmt.Sprintf("\n- %s: %s", policyName, deniedMessages[i])
				} else {
					errorMessage += fmt.Sprintf("\n- %s", policyName)
				}
			}
		}
		// Add guidance for AI agents
		errorMessage += "\n\nTo proceed, consider: using a different tool, modifying parameters to avoid restricted operations, or asking the user for guidance on allowed alternatives."
	} else {
		errorMessage = "Request denied by policy. Please try a different approach or ask the user for guidance."
	}

	errorData := map[string]interface{}{
		"denied_policies": deniedPolicies,
		"denied_count":    validationResults.DenyCount,
		"tool_name":       toolName,
	}

	return errorMessage, errorData
}

// buildResponseDeniedError creates an AI-friendly error message for response policy failures.
// The message helps AI agents understand why the response was blocked and what to try next.
func (g *Gateway) buildResponseDeniedError(results *ResponseValidationResults, toolName string) string {
	var deniedPolicies []string
	var deniedMessages []string

	for _, result := range results.Results {
		if result.Action == config.PolicyActionDeny {
			deniedPolicies = append(deniedPolicies, result.PolicyName)
			if result.Message != "" {
				deniedMessages = append(deniedMessages, result.Message)
			}
		}
	}

	var errorMessage string

	// Check if this was a validation timeout/error vs explicit denial
	if results.Message != "" && (len(deniedPolicies) == 0 ||
		containsAny(results.Message, "timeout", "deadline exceeded", "Failed to evaluate")) {
		// Translate technical error messages to user-friendly ones
		friendlyMessage := humanizeErrorMessage(results.Message)
		errorMessage = fmt.Sprintf("Response validation failed: %s", friendlyMessage)
		errorMessage += "\n\nThis may be a temporary issue. You can retry the request, or try with simpler parameters that produce a smaller response."
	} else if len(deniedPolicies) > 0 {
		if len(deniedPolicies) == 1 {
			if len(deniedMessages) > 0 {
				errorMessage = fmt.Sprintf("Response denied by policy '%s': %s", deniedPolicies[0], deniedMessages[0])
			} else {
				errorMessage = fmt.Sprintf("Response denied by policy '%s'", deniedPolicies[0])
			}
		} else {
			errorMessage = fmt.Sprintf("Response denied by %d policies:", len(deniedPolicies))
			for i, policyName := range deniedPolicies {
				if i < len(deniedMessages) && deniedMessages[i] != "" {
					errorMessage += fmt.Sprintf("\n- %s: %s", policyName, deniedMessages[i])
				} else {
					errorMessage += fmt.Sprintf("\n- %s", policyName)
				}
			}
		}
		errorMessage += "\n\nThe tool executed but the response was filtered. Consider requesting less sensitive data, using more specific filters, or asking the user about alternative approaches."
	} else {
		errorMessage = fmt.Sprintf("Response blocked: %s", humanizeErrorMessage(results.Message))
		errorMessage += "\n\nConsider trying a different approach or asking the user for guidance."
	}

	return errorMessage
}

// redactToolParams returns a copy of the params map with all values replaced by "[redacted]".
// This preserves the parameter names for audit visibility while protecting sensitive values.
func redactToolParams(params map[string]interface{}) map[string]interface{} {
	redacted := make(map[string]interface{}, len(params))
	for key := range params {
		redacted[key] = "[redacted]"
	}
	return redacted
}

// humanizeErrorMessage translates technical Go error messages to user-friendly descriptions
func humanizeErrorMessage(msg string) string {
	if containsAny(msg, "context deadline exceeded", "deadline exceeded") {
		return "validation timed out while processing the response"
	}
	if containsAny(msg, "context canceled") {
		return "validation was cancelled"
	}
	if containsAny(msg, "connection refused", "connection reset") {
		return "could not connect to validation service"
	}
	if containsAny(msg, "Failed to evaluate response policy") {
		// Extract the underlying cause if present
		if containsAny(msg, "deadline exceeded") {
			return "policy evaluation timed out"
		}
		return "policy evaluation failed"
	}
	return msg
}

// containsAny checks if s contains any of the substrings
func containsAny(s string, substrings ...string) bool {
	for _, sub := range substrings {
		if len(sub) > 0 && len(s) >= len(sub) {
			for i := 0; i <= len(s)-len(sub); i++ {
				if s[i:i+len(sub)] == sub {
					return true
				}
			}
		}
	}
	return false
}

// HandlePromptCall forwards prompts/get to the downstream. Prompts are not
// policy-checked (expose_prompts: false hides them instead), but every get
// writes one audit entry, including one that fails downstream.
func (g *Gateway) HandlePromptCall(ctx context.Context, req mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
	// Parse the prefixed prompt name to get client name and original prompt name
	clientName, originalPromptName, err := ParsePrefixedName(req.Params.Name)
	if err != nil {
		// The SDK only routes registered names here, so this can't happen
		// for a real request; there is no client to attribute an entry to.
		return nil, fmt.Errorf("invalid prompt name format: %w", err)
	}

	sessionID, hasSession := GetSessionIDFromContext(ctx)
	ctx = WithSessionID(ctx, sessionID)
	audit := NewPromptAuditContext(req.Params.Name, clientName, g.auditPromptArguments(req.Params.Arguments), sessionID)
	g.setAuditRequestMetadata(ctx, audit)
	start := time.Now()
	defer func() {
		audit.SetTotalBlockedMs(time.Since(start).Milliseconds())
		g.writeAuditEntry(ctx, audit)
	}()

	clientInfo, err := g.auditedSessionClient(ctx, audit, sessionID, hasSession, clientName)
	if err != nil {
		return nil, err
	}

	// Create a new request with the original prompt name
	originalReq := req
	originalReq.Params.Name = originalPromptName

	result, err := clientInfo.Client.GetPrompt(ctx, originalReq)
	if err != nil {
		audit.SetDownstreamError(DownstreamErrorCall)
		return nil, g.downstreamCallError(ctx, sessionID, clientName, clientInfo.Config, "prompts/get", err)
	}
	return result, nil
}

// handleResourceRequest forwards resources/read, for a resource or a resource
// template, to the downstream. Resources are not policy-checked
// (expose_resources: false hides them instead), but every read writes one
// audit entry, including one that fails downstream.
//
// The SDK's resource handler returns only the contents, so the downstream
// result's _meta is not passed on.
func (g *Gateway) handleResourceRequest(ctx context.Context, req mcp.ReadResourceRequest, resourceType string) ([]mcp.ResourceContents, error) {
	// Parse the prefixed URI to get client name and original URI
	clientName, originalURI, err := ParsePrefixedName(req.Params.URI)
	if err != nil {
		// As for prompts, the SDK only routes registered URIs here.
		return nil, fmt.Errorf("invalid %s URI format: %w", resourceType, err)
	}

	sessionID, hasSession := GetSessionIDFromContext(ctx)
	ctx = WithSessionID(ctx, sessionID)
	auditURI := req.Params.URI
	if !g.config.Audit.ShouldIncludeArgumentValues() {
		auditURI = PrefixName(clientName, redactResourceURI(originalURI))
	}
	audit := NewResourceAuditContext(auditURI, clientName, sessionID)
	g.setAuditRequestMetadata(ctx, audit)
	start := time.Now()
	defer func() {
		audit.SetTotalBlockedMs(time.Since(start).Milliseconds())
		g.writeAuditEntry(ctx, audit)
	}()

	clientInfo, err := g.auditedSessionClient(ctx, audit, sessionID, hasSession, clientName)
	if err != nil {
		return nil, err
	}

	// Create a new request with the original URI
	originalReq := req
	originalReq.Params.URI = originalURI

	result, err := clientInfo.Client.ReadResource(ctx, originalReq)
	if err != nil {
		audit.SetDownstreamError(DownstreamErrorCall)
		return nil, g.downstreamCallError(ctx, sessionID, clientName, clientInfo.Config, "resources/read", err)
	}
	return result.Contents, nil
}

// Resource handler function
func (g *Gateway) HandleResourceCall(ctx context.Context, req mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
	return g.handleResourceRequest(ctx, req, "resource")
}

// Resource template handler function
func (g *Gateway) HandleResourceTemplateCall(ctx context.Context, req mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
	return g.handleResourceRequest(ctx, req, "resource template")
}

// setAuditRequestMetadata records the client IP, User-Agent and request ID
// the middleware put on ctx.
func (g *Gateway) setAuditRequestMetadata(ctx context.Context, audit *AuditContext) {
	clientIP, _ := GetClientIP(ctx)
	userAgent, _ := GetUserAgent(ctx)
	requestID, _ := GetRequestID(ctx)
	audit.entry.UpstreamRequest.ClientIP = clientIP
	audit.entry.UpstreamRequest.RequestID = requestID
	audit.SetUserAgent(userAgent)
}

// auditPromptArguments returns prompt arguments as the audit entry records
// them: as sent, or with values redacted when include_argument_values is
// false, exactly like tool params. Nil when there are none.
func (g *Gateway) auditPromptArguments(args map[string]string) map[string]interface{} {
	if len(args) == 0 {
		return nil
	}
	params := make(map[string]interface{}, len(args))
	for k, v := range args {
		params[k] = v
	}
	if !g.config.Audit.ShouldIncludeArgumentValues() {
		return redactToolParams(params)
	}
	return params
}

// redactResourceURI returns uri without query string, fragment or userinfo,
// the parts where a templated URI carries tokens. Audit entries use it when
// include_argument_values is false, and logs always use it. It works on the
// string rather than url.Parse because resource URIs use arbitrary schemes and
// need not parse.
//
// A password can hold an unescaped '/', '?' or '#', so the userinfo search
// runs over the whole URI before anything is cut. Any '@' could end userinfo
// except one starting a path segment (as in "@scope/pkg"). When the last such
// '@' sits inside the authority, the host and path after it are kept as
// usual. When it sits past a '/', '?' or '#' there is no telling userinfo from
// an ordinary '@', so only the host after it is kept: that can name the wrong
// host for a URI like "mail://box/user@example.com", but it never keeps text
// that may be a credential. An opaque URI with an '@' anywhere keeps only its
// scheme. Path segments are otherwise kept verbatim: they identify the
// resource, though a template that puts a secret in the path still records it.
//
// TODO: replace with an exported any-scheme helper in internal/redact once
// #181 lands (not redact.URL, which blanks non-http URIs).
func redactResourceURI(uri string) string {
	scheme, rest, hasAuthority := strings.Cut(uri, "://")
	if !hasAuthority {
		if opaqueScheme, _, hasScheme := strings.Cut(uri, ":"); hasScheme && strings.Contains(uri, "@") {
			return opaqueScheme + ":"
		}
		return stripQueryAndFragment(uri)
	}
	at := lastUserinfoAt(rest)
	if at < 0 {
		return scheme + "://" + stripQueryAndFragment(rest)
	}
	afterAt := stripQueryAndFragment(rest[at+1:])
	if strings.ContainsAny(rest[:at], "/?#") {
		host, _, _ := strings.Cut(afterAt, "/")
		return scheme + "://" + host
	}
	return scheme + "://" + afterAt
}

// lastUserinfoAt returns the index in rest (a URI after "scheme://") of the
// last '@' that could end userinfo, or -1 if there is none. An '@' right after
// a '/' in the path starts a path segment and is ordinary, unless the text
// before the first '/' looks like "user:password" (a ':' not followed by a
// numeric port): then a password ending in '/' would otherwise leak, as in
// "s3://key:secret/@bucket". Past a '?' or '#' every '@' counts, since the
// '?' or '#' may itself be part of a password.
func lastUserinfoAt(rest string) int {
	pathEnd := strings.IndexAny(rest, "?#")
	if pathEnd < 0 {
		pathEnd = len(rest)
	}
	leadingAtIsOrdinary := !looksLikeUserinfo(rest[:pathEnd])
	for i := len(rest) - 1; i >= 0; i-- {
		if rest[i] != '@' {
			continue
		}
		if leadingAtIsOrdinary && i > 0 && i < pathEnd && rest[i-1] == '/' {
			continue
		}
		return i
	}
	return -1
}

// looksLikeUserinfo reports whether the text before the first '/' of a URI
// path holds a ':' that can't be a host:port separator, so it may be the
// "user:password" of a password containing '/'. A bracketed IPv6 host's
// colons are ignored.
func looksLikeUserinfo(beforeQuery string) bool {
	hostPort, _, _ := strings.Cut(beforeQuery, "/")
	if end := strings.LastIndex(hostPort, "]"); end >= 0 {
		hostPort = hostPort[end+1:]
	}
	colon := strings.LastIndex(hostPort, ":")
	if colon < 0 {
		return false
	}
	port := hostPort[colon+1:]
	return port == "" || strings.Trim(port, "0123456789") != ""
}

func stripQueryAndFragment(uri string) string {
	if i := strings.IndexAny(uri, "?#"); i >= 0 {
		return uri[:i]
	}
	return uri
}

// DiscoverPassThroughTools implements PassThroughDiscoveryProvider interface.
// It triggers discovery for pass-through clients that weren't discovered at startup,
// using credentials from the current request context.
// Uses singleflight to deduplicate concurrent requests for the same session/client.
func (g *Gateway) DiscoverPassThroughTools(ctx context.Context, sessionID string, clientName string) (*DiscoveryResult, error) {
	// Build singleflight key: sessionID/clientName (clientName may be empty for "all clients")
	singleflightKey := sessionID + "/" + clientName

	result, err, shared := g.discoverToolsGroup.Do(singleflightKey, func() (interface{}, error) {
		return g.doDiscoverPassThroughTools(ctx, sessionID, clientName)
	})

	if err != nil {
		return nil, err
	}

	discoveryResult := result.(*DiscoveryResult)

	// Mark the result as shared if this request waited for another's discovery
	if shared {
		// Copy the result to avoid mutating the shared instance
		sharedResult := *discoveryResult
		sharedResult.Shared = true
		return &sharedResult, nil
	}

	return discoveryResult, nil
}

// doDiscoverPassThroughTools performs the actual discovery logic.
// This is called within singleflight to deduplicate concurrent requests.
func (g *Gateway) doDiscoverPassThroughTools(ctx context.Context, sessionID string, clientName string) (*DiscoveryResult, error) {
	g.logger.Info(ctx, "Triggering pass-through tool discovery",
		zap.String("session_id", sessionID),
		zap.String("client_filter", clientName))

	result := &DiscoveryResult{
		DiscoveredClients: []DiscoveredClientInfo{},
		AlreadyConnected:  []string{},
		Errors:            []DiscoveryError{},
	}

	// Get all client configs
	configs := g.clientManager.GetClientConfigs()

	// Filter to only pass-through clients
	var passThroughClients []string
	for name, cfg := range configs {
		if !cfg.Auth.PassThrough.Enabled {
			continue
		}
		// If a specific client was requested, filter to that one
		if clientName != "" && name != clientName {
			continue
		}
		passThroughClients = append(passThroughClients, name)
	}

	if len(passThroughClients) == 0 {
		if clientName != "" {
			return nil, fmt.Errorf("client '%s' is not configured or is not a pass-through client", clientName)
		}
		g.logger.Info(ctx, "No pass-through clients configured")
		return result, nil
	}

	// Check which clients are already connected for this session
	for _, name := range passThroughClients {
		existingClient, err := g.clientManager.GetSessionClient(sessionID, name)
		if err == nil && existingClient != nil && existingClient.Client != nil {
			// Client already connected — ensure tools are registered globally.
			// After a gateway restart, the session may have reconnected clients
			// but the MCP server's tool handlers may not be registered yet.
			for _, tool := range existingClient.Tools {
				prefixedTool := tool
				prefixedTool.Name = PrefixName(name, tool.Name)
				prefixedTool.DeferLoading = true
				if g.server.GetTool(prefixedTool.Name) == nil {
					g.server.AddTool(prefixedTool, g.handleToolCallWithErrorHandling)
				}
			}
			result.AlreadyConnected = append(result.AlreadyConnected, name)
			g.logger.Debug(ctx, "Client already connected for session",
				zap.String("session_id", sessionID),
				zap.String("client", name))
			continue
		}

		// Attempt to create/connect to this client
		cfg := configs[name]
		clientInfo, err := g.clientManager.CreateSingleSessionClient(ctx, sessionID, name, cfg)
		if err != nil {
			// The raw error can carry the downstream URL and any credential in
			// it, so the agent gets a fixed message and the log gets the detail.
			result.Errors = append(result.Errors, DiscoveryError{
				ClientName: name,
				Error:      safeDownstreamConnectError(name, cfg, err).Error(),
			})
			g.logger.Warn(ctx, "Failed to connect to pass-through client",
				zap.String("session_id", sessionID),
				zap.String("client", name),
				redactedErrorField(err))
			continue
		}

		// Register discovered tools globally (not per-session)
		// Using AddTool instead of AddSessionTool ensures the tool always exists in the SDK's registry,
		// even after the session expires. This allows our handler to return a helpful error message
		// guiding the user to reconnect, rather than the SDK returning an unhelpful "tool not found" error.
		if len(clientInfo.Tools) > 0 {
			toolNames := make([]string, 0, len(clientInfo.Tools))
			newlyRegistered := make([]string, 0)
			for _, tool := range clientInfo.Tools {
				prefixedTool := tool
				prefixedTool.Name = PrefixName(name, tool.Name)
				prefixedTool.DeferLoading = true

				// Check if this tool is already registered globally (from a previous session)
				existingTool := g.server.GetTool(prefixedTool.Name)
				if existingTool == nil {
					// Register globally so it persists across session lifecycles
					g.server.AddTool(prefixedTool, g.handleToolCallWithErrorHandling)
					newlyRegistered = append(newlyRegistered, prefixedTool.Name)
				}
				toolNames = append(toolNames, tool.Name)
			}

			result.DiscoveredClients = append(result.DiscoveredClients, DiscoveredClientInfo{
				ClientName: name,
				ToolCount:  len(toolNames),
				Tools:      toolNames,
			})

			if len(newlyRegistered) > 0 {
				g.logger.Debug(ctx, "Registered pass-through tools globally",
					zap.String("session_id", sessionID),
					zap.String("client", name),
					zap.Strings("tools", newlyRegistered))
			}

			g.logger.Info(ctx, "Discovered and registered tools from pass-through client",
				zap.String("session_id", sessionID),
				zap.String("client", name),
				zap.Int("tools_count", len(toolNames)))
		}
	}

	// Notify the requesting session that the tool list may have changed.
	// This is necessary because the MCP client may have lost its tool registrations
	// (e.g., after a transport reconnect) even though the gateway still has the tools.
	// By sending tools/list_changed, the client will call tools/list to refresh its registry.
	if len(result.AlreadyConnected) > 0 || len(result.DiscoveredClients) > 0 {
		if err := g.server.SendNotificationToClient(ctx, mcp.MethodNotificationToolsListChanged, nil); err != nil {
			g.logger.Debug(ctx, "Failed to send tools/list_changed notification to requesting session",
				zap.String("session_id", sessionID),
				zap.Error(err))
		} else {
			g.logger.Debug(ctx, "Sent tools/list_changed notification to requesting session",
				zap.String("session_id", sessionID))
		}
	}

	return result, nil
}
