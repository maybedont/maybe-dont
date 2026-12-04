package gateway

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/maybedont/maybe-dont/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGenerateAuditReport_EmptyFile(t *testing.T) {
	ctx := context.Background()
	logger := newTestLogger(t)

	// Create an empty audit log file
	tmpDir := t.TempDir()
	auditPath := filepath.Join(tmpDir, "empty_audit.log")
	err := os.WriteFile(auditPath, []byte{}, 0o644)
	require.NoError(t, err)

	cfg := &config.Config{}
	cfg.NativeTools.AuditLog.Enabled = true
	cfg.NativeTools.AuditLog.MaxEntries = 1000
	cfg.NativeTools.AuditReport.Enabled = true
	cfg.NativeTools.AuditReport.MaxEntries = 1000
	cfg.Validation.AI.APIKey = "test-key" // Required to get past the API key check

	handler := NewNativeToolsHandler(cfg, logger, auditPath)

	req := mcp.CallToolRequest{}
	req.Params.Name = ToolGenerateAuditReport
	req.Params.Arguments = map[string]interface{}{}

	result, err := handler.handleGenerateAuditReport(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.False(t, result.IsError, "Should not return error for empty file")

	// Verify the message indicates no entries found
	textContent, ok := mcp.AsTextContent(result.Content[0])
	require.True(t, ok)
	assert.Contains(t, textContent.Text, "No audit log entries found",
		"Should indicate no entries found for empty file")
}

func TestGenerateAuditReport_FileDoesNotExist(t *testing.T) {
	ctx := context.Background()
	logger := newTestLogger(t)

	auditPath := "/tmp/non_existent_audit_log_report_test_12345.log"

	cfg := &config.Config{}
	cfg.NativeTools.AuditLog.Enabled = true
	cfg.NativeTools.AuditLog.MaxEntries = 1000
	cfg.NativeTools.AuditReport.Enabled = true
	cfg.NativeTools.AuditReport.MaxEntries = 1000
	cfg.Validation.AI.APIKey = "test-key"

	// Ensure file doesn't exist
	_ = os.Remove(auditPath)

	handler := NewNativeToolsHandler(cfg, logger, auditPath)

	req := mcp.CallToolRequest{}
	req.Params.Name = ToolGenerateAuditReport
	req.Params.Arguments = map[string]interface{}{}

	result, err := handler.handleGenerateAuditReport(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.False(t, result.IsError, "Should not return error for non-existent file")

	// Verify the message indicates no entries found
	textContent, ok := mcp.AsTextContent(result.Content[0])
	require.True(t, ok)
	assert.Contains(t, textContent.Text, "No audit log entries found",
		"Should indicate no entries found for non-existent file")
}

func TestGenerateAuditReport_AllEntriesOlderThanTimeWindow(t *testing.T) {
	ctx := context.Background()
	logger := newTestLogger(t)

	// Create a file with entries from 30 days ago
	tmpDir := t.TempDir()
	auditPath := filepath.Join(tmpDir, "old_audit.log")

	oldTime := float64(time.Now().Add(-30 * 24 * time.Hour).Unix())
	entries := []string{
		fmt.Sprintf(`{"level":"info","ts":%f,"msg":"Tool call audit","logger":"audit","audit":{"tool":{"name":"create_issue","client":"github","prefixed_name":"github__create_issue"},"action":"allow"}}`, oldTime),
		fmt.Sprintf(`{"level":"info","ts":%f,"msg":"Tool call audit","logger":"audit","audit":{"tool":{"name":"delete_bucket","client":"aws","prefixed_name":"aws__delete_bucket"},"action":"deny"}}`, oldTime+1),
	}
	content := ""
	for _, entry := range entries {
		content += entry + "\n"
	}
	err := os.WriteFile(auditPath, []byte(content), 0o644)
	require.NoError(t, err)

	cfg := &config.Config{}
	cfg.NativeTools.AuditLog.Enabled = true
	cfg.NativeTools.AuditLog.MaxEntries = 1000
	cfg.NativeTools.AuditReport.Enabled = true
	cfg.NativeTools.AuditReport.MaxEntries = 1000
	cfg.Validation.AI.APIKey = "test-key"

	handler := NewNativeToolsHandler(cfg, logger, auditPath)

	// Test with default 24h time range - should return no entries message
	t.Run("Default24hTimeRange", func(t *testing.T) {
		req := mcp.CallToolRequest{}
		req.Params.Name = ToolGenerateAuditReport
		req.Params.Arguments = map[string]interface{}{}

		result, err := handler.handleGenerateAuditReport(ctx, req)
		require.NoError(t, err)
		require.False(t, result.IsError)

		textContent, ok := mcp.AsTextContent(result.Content[0])
		require.True(t, ok)
		assert.Contains(t, textContent.Text, "No audit log entries found",
			"Should indicate no entries found when all entries are older than 24h")
	})

	// Test with 7d time range - should return no entries message
	t.Run("SevenDayTimeRange", func(t *testing.T) {
		req := mcp.CallToolRequest{}
		req.Params.Name = ToolGenerateAuditReport
		req.Params.Arguments = map[string]interface{}{
			"time_range": "7d",
		}

		result, err := handler.handleGenerateAuditReport(ctx, req)
		require.NoError(t, err)
		require.False(t, result.IsError)

		textContent, ok := mcp.AsTextContent(result.Content[0])
		require.True(t, ok)
		assert.Contains(t, textContent.Text, "No audit log entries found",
			"Should indicate no entries found when all entries are older than 7 days")
	})
}

func TestGetEntriesForReport_LimitReturnsMostRecentEntries(t *testing.T) {
	ctx := context.Background()
	logger := newTestLogger(t)

	// Create a file with 5 entries, we'll limit to 2
	tmpDir := t.TempDir()
	auditPath := filepath.Join(tmpDir, "limit_test_audit.log")

	now := float64(time.Now().Unix())
	entries := []string{
		fmt.Sprintf(`{"level":"info","ts":%f,"msg":"audit","audit":{"tool":{"name":"oldest","client":"test","prefixed_name":"tool_oldest"},"action":"allow"}}`, now-4),
		fmt.Sprintf(`{"level":"info","ts":%f,"msg":"audit","audit":{"tool":{"name":"second_oldest","client":"test","prefixed_name":"tool_second_oldest"},"action":"allow"}}`, now-3),
		fmt.Sprintf(`{"level":"info","ts":%f,"msg":"audit","audit":{"tool":{"name":"middle","client":"test","prefixed_name":"tool_middle"},"action":"allow"}}`, now-2),
		fmt.Sprintf(`{"level":"info","ts":%f,"msg":"audit","audit":{"tool":{"name":"second_newest","client":"test","prefixed_name":"tool_second_newest"},"action":"deny"}}`, now-1),
		fmt.Sprintf(`{"level":"info","ts":%f,"msg":"audit","audit":{"tool":{"name":"newest","client":"test","prefixed_name":"tool_newest"},"action":"allow"}}`, now),
	}
	content := ""
	for _, entry := range entries {
		content += entry + "\n"
	}
	err := os.WriteFile(auditPath, []byte(content), 0o644)
	require.NoError(t, err)

	cfg := &config.Config{}
	cfg.NativeTools.AuditLog.Enabled = true
	cfg.NativeTools.AuditLog.MaxEntries = 1000
	cfg.NativeTools.AuditReport.Enabled = true
	cfg.NativeTools.AuditReport.MaxEntries = 2 // Limit to 2 entries
	cfg.Validation.AI.APIKey = "test-key"

	handler := NewNativeToolsHandler(cfg, logger, auditPath)

	// Get entries for report with the limit of 2
	resultEntries, stats, err := handler.getEntriesForReport(ctx, "7d")
	require.NoError(t, err)

	// Should only have 2 entries
	assert.Len(t, resultEntries, 2, "Should return only 2 entries due to limit")

	// Verify statistics reflect only the 2 entries analyzed
	assert.Equal(t, 2, stats.TotalRequests, "Stats should reflect only the limited entries")

	// Verify the most recent entries are returned (newest first after reversal)
	// The entries should be: tool_newest (first), tool_second_newest (second)
	require.NotNil(t, resultEntries[0].Audit)
	assert.Equal(t, "tool_newest", resultEntries[0].Audit.Tool.PrefixedName,
		"First entry should be the most recent (tool_newest)")

	require.NotNil(t, resultEntries[1].Audit)
	assert.Equal(t, "tool_second_newest", resultEntries[1].Audit.Tool.PrefixedName,
		"Second entry should be the second most recent (tool_second_newest)")

	// Verify stats count the statuses of the returned entries
	// tool_newest = success, tool_second_newest = denied
	assert.Equal(t, 1, stats.SuccessCount, "Should have 1 success from the 2 most recent")
	assert.Equal(t, 1, stats.DeniedCount, "Should have 1 denied from the 2 most recent")
}

func TestGetEntriesForReport_AllTimeRange(t *testing.T) {
	ctx := context.Background()
	logger := newTestLogger(t)

	// Create a file with old entries
	tmpDir := t.TempDir()
	auditPath := filepath.Join(tmpDir, "all_time_audit.log")

	// Create entries from 60 days ago
	oldTime := float64(time.Now().Add(-60 * 24 * time.Hour).Unix())
	entries := []string{
		fmt.Sprintf(`{"level":"info","ts":%f,"msg":"audit","audit":{"tool":{"name":"old_tool_1","client":"test","prefixed_name":"old_tool_1"},"action":"allow"}}`, oldTime),
		fmt.Sprintf(`{"level":"info","ts":%f,"msg":"audit","audit":{"tool":{"name":"old_tool_2","client":"test","prefixed_name":"old_tool_2"},"action":"allow"}}`, oldTime+1),
	}
	content := ""
	for _, entry := range entries {
		content += entry + "\n"
	}
	err := os.WriteFile(auditPath, []byte(content), 0o644)
	require.NoError(t, err)

	cfg := &config.Config{}
	cfg.NativeTools.AuditLog.Enabled = true
	cfg.NativeTools.AuditLog.MaxEntries = 1000
	cfg.NativeTools.AuditReport.Enabled = true
	cfg.NativeTools.AuditReport.MaxEntries = 1000
	cfg.Validation.AI.APIKey = "test-key"

	handler := NewNativeToolsHandler(cfg, logger, auditPath)

	// Get entries with "all" time range - should include all entries regardless of age
	resultEntries, stats, err := handler.getEntriesForReport(ctx, "all")
	require.NoError(t, err)

	assert.Len(t, resultEntries, 2, "Should return all entries with 'all' time range")
	assert.Equal(t, 2, stats.TotalRequests)
}

func TestParseTimeRange(t *testing.T) {
	tests := []struct {
		input       string
		expected    time.Duration
		expectError bool
	}{
		// Go standard duration format
		{"1h", 1 * time.Hour, false},
		{"30m", 30 * time.Minute, false},
		{"1h30m", 90 * time.Minute, false},
		{"45s", 45 * time.Second, false},
		{"2h45m30s", 2*time.Hour + 45*time.Minute + 30*time.Second, false},

		// Extended formats - days
		{"1d", 24 * time.Hour, false},
		{"7d", 7 * 24 * time.Hour, false},
		{"30d", 30 * 24 * time.Hour, false},

		// Extended formats - weeks
		{"1w", 7 * 24 * time.Hour, false},
		{"2w", 14 * 24 * time.Hour, false},

		// Special values
		{"all", 0, false},
		{"", 0, false},

		// Invalid formats
		{"invalid", 0, true},
		{"7x", 0, true},
		{"abc123", 0, true},
	}

	for _, tc := range tests {
		t.Run(tc.input, func(t *testing.T) {
			result, err := ParseTimeRange(tc.input)
			if tc.expectError {
				assert.Error(t, err, "ParseTimeRange(%q) should return error", tc.input)
			} else {
				require.NoError(t, err, "ParseTimeRange(%q) should not return error", tc.input)
				assert.Equal(t, tc.expected, result,
					"ParseTimeRange(%q) should return %v", tc.input, tc.expected)
			}
		})
	}
}

func TestGetEntriesForReport_IncludesEntriesWithoutTool(t *testing.T) {
	// Tests that a report over a mixed log counts CLI entries (which have no tool
	// section) without panicking, keeps tool/client stats to entries that have a
	// tool, and lists CLI denials in the sample sections sent to the AI.
	auditPath := writeDirectAuditLog(t, []auditLogFixture{
		{id: "mcp-allow", source: "mcp", tool: fixtureGitHubTool, action: "allow"},
		{id: "cli-allow", source: "cli", cli: &AuditCLIInfo{Command: "ls"}, action: "allow"},
		{id: "cli-deny", source: "cli", cli: fixtureGhCLI, action: "deny"},
		{id: "cli-audit", source: "cli", cli: &AuditCLIInfo{Command: "kubectl", Arguments: []string{"delete", "pod"}}, action: "allow", actionReason: "audit_mode"},
		{id: "cli-failopen", source: "cli", cli: &AuditCLIInfo{Command: "aws", Arguments: []string{"s3", "rm"}}, action: "allow", actionReason: "fail_open"},
		{id: "mcp-deny", source: "mcp", tool: fixtureGitHubTool, action: "deny", actionReason: "request_policy"},
	})

	cfg := &config.Config{}
	cfg.NativeTools.AuditReport.Enabled = true
	cfg.NativeTools.AuditReport.MaxEntries = 1000
	handler := NewNativeToolsHandler(cfg, newTestLogger(t), auditPath)

	entries, stats, err := handler.getEntriesForReport(context.Background(), "7d")
	require.NoError(t, err)
	require.Len(t, entries, 6)

	assert.Equal(t, 6, stats.TotalRequests)
	assert.Equal(t, 4, stats.SuccessCount)
	assert.Equal(t, 2, stats.DeniedCount)
	assert.Equal(t, 1, stats.AuditOnlyDenials)
	assert.Equal(t, 1, stats.TimeoutFailures)
	assert.Equal(t, map[string]int{"github__create_issue": 2}, stats.TopTools)
	assert.Equal(t, 1, stats.UniqueTools)
	assert.Equal(t, 1, stats.UniqueClients)

	var summary string
	require.NotPanics(t, func() { summary = handler.prepareEntrySummary(entries, stats) })
	assert.Contains(t, summary, "CLI: gh", "CLI denial should appear in the denied samples")
	assert.Contains(t, summary, "CLI: kubectl", "CLI audit-only denial should appear in its samples")
	assert.Contains(t, summary, "CLI: aws", "CLI fail-open entry should appear in its samples")
}

func TestGetEntriesForReport_AsyncCompletionRowsNotCountedAsRequests(t *testing.T) {
	// Tests that async_completion follow-up rows, which repeat the original action
	// after AI rules finish, don't count as extra requests, while the AI denials
	// recorded only on those rows still reach the denied-by-policy tally. The denied
	// samples sent to the AI must agree with the totals, listing each request once.
	asyncAIDeny := &AuditValidationInfo{AI: &AuditAIResult{Action: "deny", DecidingRule: "ai-no-destructive"}}
	tests := []struct {
		name         string
		fixtures     []auditLogFixture
		wantTotal    int
		wantSuccess  int
		wantDenied   int
		wantTopTools map[string]int
		wantByPolicy map[string]int
		// wantDeniedSamples counts lines in the "Sample Denied Requests" section.
		wantDeniedSamples int
	}{
		{
			name: "CLI deny with async deny",
			fixtures: []auditLogFixture{
				{id: "cli-1", source: "cli", cli: fixtureGhCLI, action: "deny", actionReason: "request_policy"},
				{id: "cli-1-async", source: "cli", cli: fixtureGhCLI, action: "deny", actionReason: "async_completion", requestValidation: asyncAIDeny},
			},
			wantTotal: 1, wantSuccess: 0, wantDenied: 1,
			wantTopTools:      map[string]int{},
			wantByPolicy:      map[string]int{"ai-no-destructive": 1},
			wantDeniedSamples: 1,
		},
		{
			name: "CLI allow with async AI deny",
			fixtures: []auditLogFixture{
				{id: "cli-1", source: "cli", cli: fixtureGhCLI, action: "allow"},
				{id: "cli-1-async", source: "cli", cli: fixtureGhCLI, action: "allow", actionReason: "async_completion", requestValidation: asyncAIDeny},
			},
			wantTotal: 1, wantSuccess: 1, wantDenied: 0,
			wantTopTools: map[string]int{},
			wantByPolicy: map[string]int{"ai-no-destructive": 1},
		},
		{
			name: "intercept deny with async completion",
			fixtures: []auditLogFixture{
				{id: "int-1", source: "intercept", tool: fixtureGitHubTool, action: "deny", actionReason: "request_policy"},
				{id: "int-1-async", source: "intercept", tool: fixtureGitHubTool, action: "deny", actionReason: "async_completion", requestValidation: asyncAIDeny},
			},
			wantTotal: 1, wantSuccess: 0, wantDenied: 1,
			wantTopTools:      map[string]int{"github__create_issue": 1},
			wantByPolicy:      map[string]int{"ai-no-destructive": 1},
			wantDeniedSamples: 1,
		},
		{
			name: "mixed CLI, intercept and MCP",
			fixtures: []auditLogFixture{
				{id: "mcp-1", source: "mcp", tool: fixtureGitHubTool, action: "allow"},
				{id: "cli-1", source: "cli", cli: fixtureGhCLI, action: "allow"},
				{id: "int-1", source: "intercept", tool: fixtureGitHubTool, action: "allow"},
				{id: "cli-1-async", source: "cli", cli: fixtureGhCLI, action: "allow", actionReason: "async_completion"},
				{id: "int-1-async", source: "intercept", tool: fixtureGitHubTool, action: "allow", actionReason: "async_completion"},
			},
			wantTotal: 3, wantSuccess: 3, wantDenied: 0,
			wantTopTools: map[string]int{"github__create_issue": 2},
			wantByPolicy: map[string]int{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &config.Config{}
			cfg.NativeTools.AuditReport.Enabled = true
			cfg.NativeTools.AuditReport.MaxEntries = 1000
			handler := NewNativeToolsHandler(cfg, newTestLogger(t), writeDirectAuditLog(t, tt.fixtures))

			entries, stats, err := handler.getEntriesForReport(context.Background(), "7d")
			require.NoError(t, err)
			assert.Len(t, entries, len(tt.fixtures), "async rows are still returned to the report")
			assert.Equal(t, tt.wantTotal, stats.TotalRequests)
			assert.Equal(t, tt.wantSuccess, stats.SuccessCount)
			assert.Equal(t, tt.wantDenied, stats.DeniedCount)
			assert.Equal(t, 0, stats.ErrorCount)
			assert.Equal(t, tt.wantTopTools, stats.TopTools)
			assert.Equal(t, tt.wantByPolicy, stats.DeniedByPolicy)

			summary := handler.prepareEntrySummary(entries, stats)
			_, deniedSection, found := strings.Cut(summary, "Sample Denied Requests")
			require.True(t, found, "summary should have a denied samples section")
			assert.Equal(t, tt.wantDeniedSamples, strings.Count(deniedSection, "\n  - "),
				"each denied request should be sampled once:\n%s", deniedSection)
		})
	}
}

func TestGetEntriesForReport_CountsOutcomesOnce(t *testing.T) {
	// Tests that every request lands in exactly one of success, denied, redacted
	// and errors: a redact is neither an allow nor an error, a call that failed
	// downstream is an error rather than a success, and a fail_open from
	// response validation counts as a timeout failure.
	tests := []struct {
		name            string
		fixtures        []auditLogFixture
		wantSuccess     int
		wantDenied      int
		wantRedacted    int
		wantErrors      int
		wantFailOpen    int
		wantAuditOnly   int
		wantAuditRedact int
		wantSummaryLine string
	}{
		{
			name: "redact",
			fixtures: []auditLogFixture{
				{id: "mcp-redact", source: "mcp", tool: fixtureGitHubTool, action: "redact", actionReason: "response_policy"},
				{id: "intercept-redact", source: "intercept", tool: fixtureGitHubTool, action: "redact"},
			},
			wantRedacted:    2,
			wantSummaryLine: "Success: 0, Denied: 0, Redacted: 2, Errors: 0",
		},
		{
			name: "response fail_open",
			fixtures: []auditLogFixture{
				{id: "mcp-failopen", source: "mcp", tool: fixtureGitHubTool, action: "allow", actionReason: "fail_open"},
			},
			wantSuccess:     1,
			wantFailOpen:    1,
			wantSummaryLine: "Success: 1, Denied: 0, Redacted: 0, Errors: 0",
		},
		{
			name: "downstream errors",
			fixtures: []auditLogFixture{
				{id: "mcp-ok", source: "mcp", tool: fixtureGitHubTool, action: "allow"},
				{id: "mcp-connect", source: "mcp", tool: fixtureGitHubTool, action: "allow", downstreamError: "connect"},
				{id: "mcp-call-audit", source: "mcp", tool: fixtureGitHubTool, action: "allow", actionReason: "audit_mode", downstreamError: "call"},
			},
			wantSuccess:     1,
			wantErrors:      2,
			wantAuditOnly:   1,
			wantSummaryLine: "Success: 1, Denied: 0, Redacted: 0, Errors: 2",
		},
		{
			name: "audit_only deny and redact",
			fixtures: []auditLogFixture{
				{id: "mcp-audit-deny", source: "mcp", tool: fixtureGitHubTool, action: "allow", actionReason: "audit_mode", recommendedAction: "deny"},
				{id: "mcp-audit-redact", source: "mcp", tool: fixtureGitHubTool, action: "allow", actionReason: "audit_mode", recommendedAction: "redact"},
			},
			wantSuccess:     2,
			wantAuditOnly:   1,
			wantAuditRedact: 1,
			wantSummaryLine: "Audit-Only Redactions (would be redacted if enabled): 1",
		},
		{
			// An audit_only request deny whose response an enforced rule redacted is
			// logged with the redact's reason, but it's still an audit-only denial.
			// An enforced deny is never one, even with a deny recommendation.
			name: "audit_only deny under an enforced redact",
			fixtures: []auditLogFixture{
				{id: "mcp-deny-redact", source: "mcp", tool: fixtureGitHubTool, action: "redact", actionReason: "response_policy", recommendedAction: "deny"},
				{id: "mcp-enforced-deny", source: "mcp", tool: fixtureGitHubTool, action: "deny", actionReason: "request_policy", recommendedAction: "deny"},
				{id: "mcp-audit-deny", source: "mcp", tool: fixtureGitHubTool, action: "allow", actionReason: "audit_mode", recommendedAction: "deny"},
			},
			wantDenied:      1,
			wantRedacted:    1,
			wantSuccess:     1,
			wantAuditOnly:   2,
			wantSummaryLine: "Success: 1, Denied: 1, Redacted: 1, Errors: 0",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &config.Config{}
			cfg.NativeTools.AuditReport.Enabled = true
			cfg.NativeTools.AuditReport.MaxEntries = 1000
			handler := NewNativeToolsHandler(cfg, newTestLogger(t), writeDirectAuditLog(t, tt.fixtures))

			entries, stats, err := handler.getEntriesForReport(context.Background(), "7d")
			require.NoError(t, err)
			assert.Equal(t, len(tt.fixtures), stats.TotalRequests)
			assert.Equal(t, tt.wantSuccess, stats.SuccessCount)
			assert.Equal(t, tt.wantDenied, stats.DeniedCount)
			assert.Equal(t, tt.wantRedacted, stats.RedactedCount)
			assert.Equal(t, tt.wantErrors, stats.ErrorCount)
			assert.Equal(t, tt.wantFailOpen, stats.TimeoutFailures)
			assert.Equal(t, tt.wantAuditOnly, stats.AuditOnlyDenials)
			assert.Equal(t, tt.wantAuditRedact, stats.AuditOnlyRedacts)
			assert.Equal(t, stats.TotalRequests, stats.SuccessCount+stats.DeniedCount+stats.RedactedCount+stats.ErrorCount,
				"each request is counted in exactly one outcome")
			assert.Contains(t, handler.prepareEntrySummary(entries, stats), tt.wantSummaryLine)
		})
	}
}

// TestGetEntriesForReport_CountsPromptAndResourceEntries verifies that prompt
// gets and resource reads count as requests with their outcome and toward
// their downstream client, but not toward the tool stats.
func TestGetEntriesForReport_CountsPromptAndResourceEntries(t *testing.T) {
	auditPath := writeDirectAuditLog(t, []auditLogFixture{
		{id: "tool", source: "mcp", method: "tools/call", tool: fixtureGitHubTool, action: "allow"},
		{id: "prompt", source: "mcp", method: "prompts/get", prompt: &AuditPromptInfo{Name: "docs__greet", Client: "docs"}, action: "allow"},
		{id: "resource", source: "mcp", method: "resources/read", resource: &AuditResourceInfo{URI: "docs__test://x", Client: "docs"}, action: "allow"},
		{id: "resource-failed", source: "mcp", method: "resources/read", resource: &AuditResourceInfo{URI: "docs__test://y", Client: "docs"}, action: "allow", downstreamError: "call"},
	})
	cfg := &config.Config{}
	cfg.NativeTools.AuditReport.Enabled = true
	cfg.NativeTools.AuditReport.MaxEntries = 1000
	handler := NewNativeToolsHandler(cfg, newTestLogger(t), auditPath)

	_, stats, err := handler.getEntriesForReport(context.Background(), "7d")
	require.NoError(t, err)
	assert.Equal(t, 4, stats.TotalRequests)
	assert.Equal(t, 3, stats.SuccessCount)
	assert.Equal(t, 1, stats.ErrorCount)
	assert.Equal(t, map[string]int{"github__create_issue": 1}, stats.TopTools)
	assert.Equal(t, 1, stats.UniqueTools)
	assert.Equal(t, map[string]int{"github": 1, "docs": 3}, stats.TopClients)
	assert.Equal(t, 2, stats.UniqueClients)
}
