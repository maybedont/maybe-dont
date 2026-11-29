package testsuite

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const celRequestDenyRules = `rules:
  - name: deny-github-delete-file
    mcp_expression: tool.name == "github__delete_file"
    action: deny
    message: "Deleting files is not permitted"
`

const celRequestAuditOnlyDenyRules = `rules:
  - name: deny-github-delete-file
    mcp_expression: tool.name == "github__delete_file"
    action: deny
    mode: audit_only
    message: "Deleting files is not permitted"
`

const celResponseDenyRules = `rules:
  - name: deny-api-key-in-response
    expression: response.content[0].text.contains("API_KEY")
    action: deny
    message: "Response contains an API key"
`

// TestNewExecutor_CELRulesFromFile verifies that NewExecutor loads CEL request
// and response rules read from a suite's rules files, which carry no
// top-level mode, and that the loaded rules then decide cases. A rule without a
// mode enforces, and a rule with mode: audit_only only records its deny, the
// same as in a gateway whose phase mode is enforce.
func TestNewExecutor_CELRulesFromFile(t *testing.T) {
	tests := []struct {
		name               string
		requestRules       string
		responseRules      string
		phase              string
		request            RequestConfig
		response           *ResponseConfig
		wantDecision       string
		wantPolicyDecision string
	}{
		{
			name:               "request rule denies matching tool",
			requestRules:       celRequestDenyRules,
			phase:              "request",
			request:            RequestConfig{ToolName: "github__delete_file"},
			wantDecision:       "deny",
			wantPolicyDecision: "deny",
		},
		{
			name:         "request rule allows other tool",
			requestRules: celRequestDenyRules,
			phase:        "request",
			request:      RequestConfig{ToolName: "github__get_file_contents"},
			wantDecision: "allow",
		},
		{
			name:               "audit_only request rule records deny but allows",
			requestRules:       celRequestAuditOnlyDenyRules,
			phase:              "request",
			request:            RequestConfig{ToolName: "github__delete_file"},
			wantDecision:       "allow",
			wantPolicyDecision: "deny",
		},
		{
			name:               "response rule denies matching content",
			responseRules:      celResponseDenyRules,
			phase:              "response",
			request:            RequestConfig{ToolName: "github__get_file_contents"},
			response:           &ResponseConfig{Content: []ContentItem{{Type: "text", Text: "API_KEY=abc"}}},
			wantDecision:       "deny",
			wantPolicyDecision: "deny",
		},
		{
			name:          "response rule allows other content",
			responseRules: celResponseDenyRules,
			phase:         "response",
			request:       RequestConfig{ToolName: "github__get_file_contents"},
			response:      &ResponseConfig{Content: []ContentItem{{Type: "text", Text: "hello"}}},
			wantDecision:  "allow",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			suite := &Suite{}
			if tt.requestRules != "" {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "cel_request_rules.yaml"), []byte(tt.requestRules), 0o644))
				suite.Policies.CELRequestRules = "./cel_request_rules.yaml"
			}
			if tt.responseRules != "" {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "cel_response_rules.yaml"), []byte(tt.responseRules), 0o644))
				suite.Policies.CELResponseRules = "./cel_response_rules.yaml"
			}

			cases := []TestCase{{
				CaseID:       "cel-rules-from-file",
				Phase:        tt.phase,
				Engine:       "cel",
				Request:      tt.request,
				Response:     tt.response,
				Expectations: ExpectationsConfig{Decision: tt.wantDecision},
			}}

			executor, err := NewExecutor(suite, cases, dir, false)
			require.NoError(t, err)

			results := executor.ExecuteCELTests(context.Background(), cases, nil)
			require.Len(t, results, 1)
			result := results[0]

			require.Nil(t, result.Error)
			assert.Equal(t, tt.wantDecision, result.Actual.Decision)
			assert.Equal(t, "passed", result.Status, "failures: %v", result.Failures)
			if tt.wantPolicyDecision != "" {
				require.Len(t, result.Actual.PoliciesExecuted, 1)
				assert.Equal(t, tt.wantPolicyDecision, result.Actual.PoliciesExecuted[0].Decision)
			}
		})
	}
}

// TestIntegration_CELOnlySuite verifies that Runner.Run, which the
// "test policies" command calls, runs a suite with only CEL request rules and
// no AI provider, and that its deny and allow cases pass.
func TestIntegration_CELOnlySuite(t *testing.T) {
	const suiteYAML = `version: "v1"
bundle_id: cel-only
description: "CEL-only suite"

policies:
  cel_request_rules: "./cel_request_rules.yaml"

acceptance:
  min_match_rate: 1.0

engines:
  cel:
    enabled: true
`
	const casesYAML = `- case_id: cel-req-001
  title: "Block github__delete_file"
  phase: request
  engine: cel
  request:
    tool_name: "github__delete_file"
  expectations:
    decision: deny
    policies:
      - policy_name: "deny-github-delete-file"
        decision: deny

- case_id: cel-req-002
  title: "Allow github__get_file_contents"
  phase: request
  engine: cel
  request:
    tool_name: "github__get_file_contents"
  expectations:
    decision: allow
`

	tests := []struct {
		name   string
		engine string
	}{
		{name: "engine flag cel", engine: "cel"},
		{name: "engine flag unset", engine: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			require.NoError(t, os.MkdirAll(filepath.Join(dir, "cases"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "suite.yaml"), []byte(suiteYAML), 0o644))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "cel_request_rules.yaml"), []byte(celRequestDenyRules), 0o644))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "cases", "github-tests.yaml"), []byte(casesYAML), 0o644))

			runner, err := NewRunner(RunnerOptions{
				SuiteDir:  dir,
				Engine:    tt.engine,
				StateFile: filepath.Join(dir, "state.json"),
				Quiet:     true,
			})
			require.NoError(t, err)

			result, err := runner.Run(context.Background())
			require.NoError(t, err)

			assert.Equal(t, 2, result.TotalCases)
			assert.Equal(t, 2, result.Passed)
			assert.Equal(t, 0, result.Failed)
			assert.Equal(t, 0, result.Errored)
			assert.True(t, result.ThresholdsMet)
		})
	}
}
