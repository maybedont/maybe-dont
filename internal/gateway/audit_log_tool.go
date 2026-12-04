package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/maybedont/maybe-dont/internal/config"
	"go.uber.org/zap"
)

// AuditLogEntry represents a parsed audit log entry.
// For the new direct JSONL format, only Audit is populated.
// For legacy zap-formatted log entries, Level/Timestamp/Caller/Message/Logger are also populated.
type AuditLogEntry struct {
	Level     string      `json:"level,omitempty"`
	Timestamp float64     `json:"ts,omitempty"`
	Caller    string      `json:"caller,omitempty"`
	Message   string      `json:"msg,omitempty"`
	Logger    string      `json:"logger,omitempty"`
	Audit     *AuditEntry `json:"audit,omitempty"`
}

// legacyAuditEntry represents the old audit entry format for backwards compatibility
type legacyAuditEntry struct {
	CreatedAt string `json:"created_at"`
	Tool      struct {
		Name         string `json:"name"`
		Client       string `json:"client"`
		PrefixedName string `json:"prefixed_name"`
	} `json:"tool"`
	// Old format had Request as separate struct
	Request *struct {
		Params     map[string]interface{} `json:"params,omitempty"`
		CalledAt   string                 `json:"called_at,omitempty"`
		DurationMs *int64                 `json:"duration_ms,omitempty"`
	} `json:"request,omitempty"`
	// Old format had IncomingRequest, new format uses UpstreamRequest
	IncomingRequest *struct {
		RequestID string `json:"id,omitempty"`
		SessionID string `json:"session_id,omitempty"`
		ClientIP  string `json:"client_ip,omitempty"`
	} `json:"incoming_request,omitempty"`
	// New format uses UpstreamRequest
	UpstreamRequest *struct {
		RequestID string `json:"id,omitempty"`
		SessionID string `json:"session_id,omitempty"`
		ClientIP  string `json:"client_ip,omitempty"`
		UserAgent string `json:"user_agent,omitempty"`
	} `json:"upstream_request,omitempty"`
	// Legacy zap format uses "cel" key (same as current JSONL format)
	RequestValidation *struct {
		CEL *AuditRulesResult `json:"cel,omitempty"`
		AI  *AuditAIResult    `json:"ai,omitempty"`
	} `json:"request_validation,omitempty"`
	ResponseValidation *struct {
		CEL *AuditRulesResult `json:"cel,omitempty"`
		AI  *AuditAIResult    `json:"ai,omitempty"`
	} `json:"response_validation,omitempty"`
	RecommendedAction string `json:"recommended_action,omitempty"`
	Action            string `json:"action"`
	ActionReason      string `json:"action_reason,omitempty"`
	DurationMs        int64  `json:"duration_ms"`
	TotalBlockedMs    int64  `json:"total_blocked_ms"`
}

// legacyLogEntry represents the old zap-formatted log entry
type legacyLogEntry struct {
	Level     string            `json:"level"`
	Timestamp float64           `json:"ts"`
	Caller    string            `json:"caller"`
	Message   string            `json:"msg"`
	Logger    string            `json:"logger"`
	Audit     *legacyAuditEntry `json:"audit"`
}

// parseAuditLine parses a line from the audit log, handling both new and legacy formats.
// New format: Direct AuditEntry JSON (from JSONLAuditWriter)
// Legacy format: Zap log entry with embedded audit field
// Returns the parsed entry and timestamp (for time-based filtering).
func parseAuditLine(line []byte) (*AuditLogEntry, time.Time, error) {
	// First, try to parse as new direct JSONL format (AuditEntry directly)
	// This format has validation_started field which is unique to new format
	var directEntry AuditEntry
	if err := json.Unmarshal(line, &directEntry); err == nil {
		// Check if this looks like a direct AuditEntry (has validation_started which is unique to new format)
		if directEntry.ValidationStarted != "" && isIdentifiableAuditEntry(&directEntry) {
			// Parse timestamp from created_at
			var entryTime time.Time
			if directEntry.CreatedAt != "" {
				if t, err := time.Parse(time.RFC3339Nano, directEntry.CreatedAt); err == nil {
					entryTime = t
				}
			}
			return &AuditLogEntry{Audit: &directEntry}, entryTime, nil
		}
	}

	// Try parsing as zap-formatted log entry
	// First check if it's a legacy format by looking for the "request" or "incoming_request" fields
	var rawEntry map[string]json.RawMessage
	if err := json.Unmarshal(line, &rawEntry); err == nil {
		if auditRaw, hasAudit := rawEntry["audit"]; hasAudit {
			// Parse the audit field to check for legacy markers
			var auditFields map[string]json.RawMessage
			if json.Unmarshal(auditRaw, &auditFields) == nil {
				_, hasRequest := auditFields["request"]
				_, hasIncomingRequest := auditFields["incoming_request"]
				_, hasCELValidation := auditFields["request_validation"]

				// If has legacy-specific fields, parse as legacy
				if hasRequest || hasIncomingRequest {
					var legacyEntry legacyLogEntry
					if err := json.Unmarshal(line, &legacyEntry); err == nil {
						if legacyEntry.Audit != nil && legacyEntry.Audit.Tool.PrefixedName != "" {
							// Convert legacy format to new format
							convertedAudit := convertLegacyEntry(legacyEntry.Audit)
							entryTime := timestampToTime(legacyEntry.Timestamp)
							return &AuditLogEntry{
								Level:     legacyEntry.Level,
								Timestamp: legacyEntry.Timestamp,
								Caller:    legacyEntry.Caller,
								Message:   legacyEntry.Message,
								Logger:    legacyEntry.Logger,
								Audit:     convertedAudit,
							}, entryTime, nil
						}
					}
				}

				// Check for legacy CEL field in request_validation
				if hasCELValidation {
					var validationFields map[string]json.RawMessage
					if json.Unmarshal(auditFields["request_validation"], &validationFields) == nil {
						if _, hasCEL := validationFields["cel"]; hasCEL {
							// Has legacy CEL field, parse as legacy
							var legacyEntry legacyLogEntry
							if err := json.Unmarshal(line, &legacyEntry); err == nil {
								if legacyEntry.Audit != nil && legacyEntry.Audit.Tool.PrefixedName != "" {
									convertedAudit := convertLegacyEntry(legacyEntry.Audit)
									entryTime := timestampToTime(legacyEntry.Timestamp)
									return &AuditLogEntry{
										Level:     legacyEntry.Level,
										Timestamp: legacyEntry.Timestamp,
										Caller:    legacyEntry.Caller,
										Message:   legacyEntry.Message,
										Logger:    legacyEntry.Logger,
										Audit:     convertedAudit,
									}, entryTime, nil
								}
							}
						}
					}
				}
			}
		}
	}

	// Try parsing as new zap-formatted log entry with new AuditEntry schema
	var newEntry AuditLogEntry
	if err := json.Unmarshal(line, &newEntry); err == nil {
		if newEntry.Audit != nil && isIdentifiableAuditEntry(newEntry.Audit) {
			entryTime := timestampToTime(newEntry.Timestamp)
			return &newEntry, entryTime, nil
		}
	}

	return nil, time.Time{}, fmt.Errorf("unable to parse audit entry")
}

// isIdentifiableAuditEntry reports whether a decoded entry is an audit record rather than
// some other JSON object that happened to unmarshal. Every writer sets source, which lets
// entries without a tool section (CLI today, prompts and resources later) through. Entries
// written before source existed are MCP tool calls, so a tool name identifies those.
func isIdentifiableAuditEntry(entry *AuditEntry) bool {
	return entry.Source != "" || (entry.Tool != nil && entry.Tool.PrefixedName != "")
}

// convertLegacyEntry converts a legacy audit entry to the new format
func convertLegacyEntry(legacy *legacyAuditEntry) *AuditEntry {
	if legacy == nil {
		return nil
	}

	entry := &AuditEntry{
		CreatedAt: legacy.CreatedAt,
		Tool: &AuditToolInfo{
			Name:         legacy.Tool.Name,
			Client:       legacy.Tool.Client,
			PrefixedName: legacy.Tool.PrefixedName,
		},
		RecommendedAction: legacy.RecommendedAction,
		Action:            legacy.Action,
		ActionReason:      legacy.ActionReason,
		DurationMs:        legacy.DurationMs,
		TotalBlockedMs:    legacy.TotalBlockedMs,
	}

	// Convert Request -> Tool params
	if legacy.Request != nil {
		entry.Tool.Params = legacy.Request.Params
		entry.Tool.CalledAt = legacy.Request.CalledAt
		entry.Tool.DurationMs = legacy.Request.DurationMs
	}

	// Convert IncomingRequest -> UpstreamRequest (old format)
	if legacy.IncomingRequest != nil {
		entry.UpstreamRequest = UpstreamRequestInfo{
			RequestID: legacy.IncomingRequest.RequestID,
			SessionID: legacy.IncomingRequest.SessionID,
			ClientIP:  legacy.IncomingRequest.ClientIP,
		}
	}
	// Copy UpstreamRequest directly (new format)
	if legacy.UpstreamRequest != nil {
		entry.UpstreamRequest = UpstreamRequestInfo{
			RequestID: legacy.UpstreamRequest.RequestID,
			SessionID: legacy.UpstreamRequest.SessionID,
			ClientIP:  legacy.UpstreamRequest.ClientIP,
			UserAgent: legacy.UpstreamRequest.UserAgent,
		}
	}

	// Copy RequestValidation (legacy format used "cel" key, which matches current format)
	if legacy.RequestValidation != nil {
		entry.RequestValidation = &AuditValidationInfo{
			CEL: legacy.RequestValidation.CEL,
			AI:  legacy.RequestValidation.AI,
		}
	}

	// Copy ResponseValidation (legacy format used "cel" key, which matches current format)
	if legacy.ResponseValidation != nil {
		entry.ResponseValidation = &AuditValidationInfo{
			CEL: legacy.ResponseValidation.CEL,
			AI:  legacy.ResponseValidation.AI,
		}
	}

	return entry
}

// AuditLogFilter represents filters for audit log queries
type AuditLogFilter struct {
	Status   string `json:"status"`
	Source   string `json:"source"`
	Method   string `json:"method"`
	ToolName string `json:"tool_name"`
	Client   string `json:"client"`
}

// auditStatus is a status value accepted by the get_audit_log status filter.
type auditStatus struct {
	name        string
	description string
	matches     func(entry *AuditEntry) bool
}

// auditStatuses lists the status filter values in the order the tool schema advertises them.
// Only add a value here when some audit writer produces entries it can match, so agents
// are never offered a filter that always returns nothing.
var auditStatuses = []auditStatus{
	{
		name:        "success",
		description: "the request was allowed (action=allow) and completed, including audit_mode and fail_open passes. Also matches async_completion follow-up rows, which repeat the original action of a request that has its own row",
		matches: func(e *AuditEntry) bool {
			return e.Action == string(config.PolicyActionAllow) && e.DownstreamError == ""
		},
	},
	{
		name:        "denied",
		description: "the request or response was blocked (action=deny). Also matches async_completion follow-up rows, which repeat the original action of a request that has its own row",
		matches:     func(e *AuditEntry) bool { return e.Action == string(config.PolicyActionDeny) },
	},
	{
		name:        "response_denied",
		description: "a response policy blocked the result (action=deny, action_reason=response_policy)",
		matches: func(e *AuditEntry) bool {
			return e.Action == string(config.PolicyActionDeny) && e.ActionReason == string(ActionReasonResponsePolicy)
		},
	},
	{
		name:        "redacted",
		description: "a response policy redacted the result (action=redact)",
		matches:     func(e *AuditEntry) bool { return e.Action == string(config.PolicyActionRedact) },
	},
	{
		name:        "error",
		description: "the request was allowed but did not complete (downstream_error is set: validation, session_expired, not_connected, connect or call). Includes prompt gets and resource reads that failed downstream",
		matches:     func(e *AuditEntry) bool { return e.DownstreamError != "" },
	},
}

// auditSources lists the source filter values: one per validation path that writes audit entries.
var auditSources = []string{"mcp", "cli", "action", "intercept"}

// auditMethods lists the method filter values: the MCP methods that write audit entries.
var auditMethods = []string{string(mcp.MethodToolsCall), string(mcp.MethodPromptsGet), string(mcp.MethodResourcesRead)}

// auditEntryMethod returns the MCP method of the entry. MCP entries written before the
// method field existed were all tool calls; entries from other sources have none.
func auditEntryMethod(entry *AuditEntry) string {
	if entry.Method == "" && auditEntrySource(entry) == "mcp" && entry.Tool != nil {
		return string(mcp.MethodToolsCall)
	}
	return entry.Method
}

// auditEntryClient returns the downstream client of a tool, prompt or resource entry.
func auditEntryClient(entry *AuditEntry) string {
	switch {
	case entry.Tool != nil:
		return entry.Tool.Client
	case entry.Prompt != nil:
		return entry.Prompt.Client
	case entry.Resource != nil:
		return entry.Resource.Client
	default:
		return ""
	}
}

// legacyAuditSource is the source of entries written before the source field existed,
// which were all MCP tool calls.
const legacyAuditSource = "mcp"

// findAuditStatus returns the status filter definition for name.
func findAuditStatus(name string) (auditStatus, bool) {
	for _, status := range auditStatuses {
		if status.name == name {
			return status, true
		}
	}
	return auditStatus{}, false
}

// auditStatusNames returns the accepted status filter values in schema order.
func auditStatusNames() []string {
	names := make([]string, 0, len(auditStatuses))
	for _, status := range auditStatuses {
		names = append(names, status.name)
	}
	return names
}

// auditEntrySource returns the validation path that produced the entry.
func auditEntrySource(entry *AuditEntry) string {
	if entry.Source == "" {
		return legacyAuditSource
	}
	return entry.Source
}

// validate rejects filter values the tool doesn't advertise. An unknown value would
// otherwise match nothing, which an agent can't tell apart from an empty log.
func (f AuditLogFilter) validate() error {
	if f.Status != "" {
		if _, ok := findAuditStatus(f.Status); !ok {
			return fmt.Errorf("invalid status %q (supported: %s)", f.Status, strings.Join(auditStatusNames(), ", "))
		}
	}
	if f.Source != "" && !slices.Contains(auditSources, f.Source) {
		return fmt.Errorf("invalid source %q (supported: %s)", f.Source, strings.Join(auditSources, ", "))
	}
	if f.Method != "" && !slices.Contains(auditMethods, f.Method) {
		return fmt.Errorf("invalid method %q (supported: %s)", f.Method, strings.Join(auditMethods, ", "))
	}
	return nil
}

// AuditLogResponse represents the response from get_audit_log
type AuditLogResponse struct {
	Entries       []AuditLogEntry `json:"entries"`
	TotalCount    int             `json:"total_count"`
	ReturnedCount int             `json:"returned_count"`
	Truncated     bool            `json:"truncated"`
}

// handleGetAuditLog handles the maybedont__get_audit_log tool call
func (h *NativeToolsHandler) handleGetAuditLog(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	h.logger.Info(ctx, "Processing get_audit_log request")

	// Parse parameters with defaults
	limit := 100
	timeRangeStr := "7d" // Default to last 7 days
	var filter AuditLogFilter

	if args, ok := req.Params.Arguments.(map[string]interface{}); ok && args != nil {
		if l, ok := args["limit"].(float64); ok {
			limit = int(l)
		}
		if tr, ok := args["time_range"].(string); ok {
			timeRangeStr = tr
		}
		if f, ok := args["filter"].(map[string]interface{}); ok {
			if s, ok := f["status"].(string); ok {
				filter.Status = s
			}
			if s, ok := f["source"].(string); ok {
				filter.Source = s
			}
			if m, ok := f["method"].(string); ok {
				filter.Method = m
			}
			if t, ok := f["tool_name"].(string); ok {
				filter.ToolName = t
			}
			if c, ok := f["client"].(string); ok {
				filter.Client = c
			}
		}
	}

	if limit < 1 {
		return mcp.NewToolResultError(fmt.Sprintf("Invalid limit: %d (must be at least 1)", limit)), nil
	}
	if err := filter.validate(); err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("Invalid filter: %v", err)), nil
	}

	// Enforce max entries limit
	if limit > h.config.NativeTools.AuditLog.MaxEntries {
		limit = h.config.NativeTools.AuditLog.MaxEntries
	}

	// Parse time range
	timeRange, err := ParseTimeRange(timeRangeStr)
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("Invalid time_range: %v", err)), nil
	}

	// Read and parse audit log file
	entries, totalCount, err := h.readAuditLogEntries(ctx, limit, timeRange, filter)
	if err != nil {
		h.logger.Error(ctx, "Failed to read audit log", zap.Error(err))
		return mcp.NewToolResultError(fmt.Sprintf("Failed to read audit log: %v", err)), nil
	}

	// Build response
	response := AuditLogResponse{
		Entries:       entries,
		TotalCount:    totalCount,
		ReturnedCount: len(entries),
		Truncated:     totalCount > len(entries),
	}

	// Serialize to JSON
	responseJSON, err := json.Marshal(response)
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("Failed to serialize response: %v", err)), nil
	}

	return mcp.NewToolResultText(string(responseJSON)), nil
}

// readAuditLogEntries reads and filters audit log entries from the configured file.
// It reads backwards from the end of the file, collecting entries until either:
//   - The limit is reached, or
//   - An entry falls outside the time range (entries are assumed chronologically ordered)
//
// A zero duration means no time filtering (collect up to limit entries).
// Returns entries newest-first (up to limit), plus a count of matching entries found.
// Note: totalCount may be less than actual total if we stop early due to time range.
func (h *NativeToolsHandler) readAuditLogEntries(ctx context.Context, limit int, timeRange time.Duration, filter AuditLogFilter) ([]AuditLogEntry, int, error) {
	auditPath := h.auditLogPath

	// Check if audit path is stderr/stdout (can't read from those)
	if auditPath == "stderr" || auditPath == "stdout" {
		return nil, 0, fmt.Errorf("cannot read audit logs when audit log path is set to %s", auditPath)
	}

	// Check if file exists
	fileInfo, err := os.Stat(auditPath)
	if err != nil {
		if os.IsNotExist(err) {
			// Return empty results if file doesn't exist
			return []AuditLogEntry{}, 0, nil
		}
		return nil, 0, fmt.Errorf("failed to stat audit file: %w", err)
	}

	fileSize := fileInfo.Size()
	if fileSize == 0 {
		return []AuditLogEntry{}, 0, nil
	}

	// Open the file
	file, err := os.Open(auditPath)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to open audit file: %w", err)
	}
	defer func() {
		_ = file.Close()
	}()

	// Calculate cutoff time if time range is specified
	var cutoffTime time.Time
	if timeRange > 0 {
		cutoffTime = time.Now().Add(-timeRange)
	}

	// Read backwards from end of file. Start non-nil so an empty result serializes
	// as "entries":[] rather than null.
	entries := []AuditLogEntry{}
	totalCount := 0

	const chunkSize = 64 * 1024 // 64KB chunks
	readPos := fileSize
	var leftover []byte // Partial line from previous chunk (accumulates for lines spanning multiple chunks)

	for readPos > 0 && len(entries) < limit {
		// Calculate chunk boundaries
		chunkStart := readPos - chunkSize
		if chunkStart < 0 {
			chunkStart = 0
		}
		chunkLen := readPos - chunkStart

		// Read the chunk
		chunk := make([]byte, chunkLen)
		if _, err := file.ReadAt(chunk, chunkStart); err != nil && err != io.EOF {
			return nil, 0, fmt.Errorf("failed to read chunk: %w", err)
		}

		// Append leftover from previous iteration (this is the end of a line that continued into next chunk)
		// This handles lines that span multiple chunks (e.g., lines > 64KB)
		if len(leftover) > 0 {
			chunk = append(chunk, leftover...)
			leftover = nil
		}

		// Find all complete lines in this chunk (reading backwards)
		lines := h.extractLinesReverse(chunk, chunkStart > 0)
		if chunkStart > 0 && len(lines.partial) > 0 {
			// Save partial line at the start for next iteration
			// This accumulates across multiple chunks for very long lines
			leftover = lines.partial
		}

		// Process lines (they come out newest-first from extractLinesReverse)
		for _, line := range lines.complete {
			if len(line) == 0 {
				continue
			}

			// Parse the line, handling both new and legacy formats
			entry, entryTime, err := parseAuditLine(line)
			if err != nil {
				h.logger.Debug(ctx, "Skipping unparseable audit log line", zap.Error(err))
				continue
			}

			// Check time range - if entry is too old, we can stop
			// (assuming log entries are chronologically ordered)
			if !cutoffTime.IsZero() && !entryTime.IsZero() {
				if entryTime.Before(cutoffTime) {
					// Entry is too old, and all earlier entries will be older too
					return entries, totalCount, nil
				}
			}

			// Apply filters
			if !h.matchesFilter(*entry, filter) {
				continue
			}

			totalCount++
			if len(entries) < limit {
				entries = append(entries, *entry)
			}
		}

		readPos = chunkStart
	}

	// Process any remaining leftover (first line of file)
	if len(leftover) > 0 && len(entries) < limit {
		entry, entryTime, err := parseAuditLine(leftover)
		if err == nil {
			if cutoffTime.IsZero() || entryTime.IsZero() || !entryTime.Before(cutoffTime) {
				if h.matchesFilter(*entry, filter) {
					totalCount++
					if len(entries) < limit {
						entries = append(entries, *entry)
					}
				}
			}
		}
	}

	return entries, totalCount, nil
}

// timestampToTime converts a float64 Unix timestamp to time.Time with nanosecond precision.
// The timestamp format is seconds since epoch, with fractional seconds for sub-second precision.
func timestampToTime(ts float64) time.Time {
	sec := int64(ts)
	nsec := int64((ts - float64(sec)) * 1e9)
	return time.Unix(sec, nsec)
}

// linesResult holds the result of extracting lines from a chunk
type linesResult struct {
	complete [][]byte // Complete lines, newest first
	partial  []byte   // Partial line at the start of chunk (if not at file start)
}

// extractLinesReverse extracts complete lines from a chunk, returning them newest-first.
// If hasMoreBefore is true, the first line in the chunk is assumed to be partial
// (continuing from a previous chunk) and is returned separately.
func (h *NativeToolsHandler) extractLinesReverse(chunk []byte, hasMoreBefore bool) linesResult {
	var result linesResult

	// Find all newline positions
	var lineEnds []int
	for i, b := range chunk {
		if b == '\n' {
			lineEnds = append(lineEnds, i)
		}
	}

	if len(lineEnds) == 0 {
		// No newlines - entire chunk is one partial line
		if hasMoreBefore {
			result.partial = chunk
		} else if len(chunk) > 0 {
			result.complete = append(result.complete, chunk)
		}
		return result
	}

	// Extract lines from end to start (newest first)
	// Last segment: from last newline+1 to end of chunk
	if lineEnds[len(lineEnds)-1] < len(chunk)-1 {
		line := chunk[lineEnds[len(lineEnds)-1]+1:]
		if len(line) > 0 {
			result.complete = append(result.complete, line)
		}
	}

	// Middle segments: between newlines (iterate backwards)
	for i := len(lineEnds) - 1; i > 0; i-- {
		start := lineEnds[i-1] + 1
		end := lineEnds[i]
		if end > start {
			result.complete = append(result.complete, chunk[start:end])
		}
	}

	// First segment: from start of chunk to first newline
	firstNewline := lineEnds[0]
	if hasMoreBefore {
		// This is a partial line continuing from previous chunk
		if firstNewline > 0 {
			result.partial = chunk[:firstNewline]
		}
	} else {
		// This is a complete line (start of file)
		if firstNewline > 0 {
			result.complete = append(result.complete, chunk[:firstNewline])
		}
	}

	return result
}

// matchesFilter checks if an audit entry matches the specified filters.
// Filters must already be validated by AuditLogFilter.validate.
func (h *NativeToolsHandler) matchesFilter(entry AuditLogEntry, filter AuditLogFilter) bool {
	audit := entry.Audit
	if audit == nil {
		return false
	}

	if filter.Status != "" {
		status, ok := findAuditStatus(filter.Status)
		if !ok || !status.matches(audit) {
			return false
		}
	}

	if filter.Source != "" && auditEntrySource(audit) != filter.Source {
		return false
	}

	if filter.Method != "" && auditEntryMethod(audit) != filter.Method {
		return false
	}

	// tool_name describes a tool call, so entries without a tool (such as CLI validations,
	// prompts and resources) never match it. Prefix matching on prefixed_name.
	if filter.ToolName != "" && (audit.Tool == nil || !strings.HasPrefix(audit.Tool.PrefixedName, filter.ToolName)) {
		return false
	}

	// client matches the downstream of a tool call, prompt get or resource read.
	if filter.Client != "" && auditEntryClient(audit) != filter.Client {
		return false
	}

	return true
}
