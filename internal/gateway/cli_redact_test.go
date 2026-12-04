package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/maybedont/maybe-dont/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest"
	"go.uber.org/zap/zaptest/observer"
)

// fakeSecretMarkers are the substrings every masking test input uses for its
// secret values. None of them may survive into a masked audit entry.
var fakeSecretMarkers = []string{"FAKE", "ghp_", "sk-"}

// assertNoFakeSecret fails the test if any fake secret marker appears in s.
func assertNoFakeSecret(t *testing.T, s string) {
	t.Helper()
	for _, marker := range fakeSecretMarkers {
		assert.NotContains(t, s, marker, "masked output leaked a secret")
	}
}

// cliMaskingCases holds commands that can be expressed both as a pre-split argv
// (the CLI validation API) and as a raw shell string (the intercept API). Both
// paths must produce the same masked command and arguments.
var cliMaskingCases = []struct {
	name        string
	shell       string
	argv        []string
	wantCommand string
	wantArgs    []string
}{
	{
		name:        "secret positional after subcommand path",
		shell:       "aws configure set aws_secret_access_key FAKE_SECRET",
		argv:        []string{"aws", "configure", "set", "aws_secret_access_key", "FAKE_SECRET"},
		wantCommand: "aws",
		wantArgs:    []string{"configure", "set", "[value]", "[value]"},
	},
	{
		name:        "secret positional after one subcommand",
		shell:       "vault login FAKE_SECRET",
		argv:        []string{"vault", "login", "FAKE_SECRET"},
		wantCommand: "vault",
		wantArgs:    []string{"login", "[value]"},
	},
	{
		name:        "short flag with attached value",
		shell:       "mysql -pFAKE_PASSWORD db",
		argv:        []string{"mysql", "-pFAKE_PASSWORD", "db"},
		wantCommand: "mysql",
		wantArgs:    []string{"-p[value]", "[value]"},
	},
	{
		name:        "url with userinfo",
		shell:       "git clone https://x:ghp_FAKE@github.com/o/r",
		argv:        []string{"git", "clone", "https://x:ghp_FAKE@github.com/o/r"},
		wantCommand: "git",
		wantArgs:    []string{"clone", "[value]"},
	},
	{
		name:        "url with secret query",
		shell:       "curl https://h/x?token=FAKE_SECRET",
		argv:        []string{"curl", "https://h/x?token=FAKE_SECRET"},
		wantCommand: "curl",
		wantArgs:    []string{"[value]"},
	},
	{
		name:        "flag value starting with a dash",
		shell:       "psql --password -FAKE_SECRET",
		argv:        []string{"psql", "--password", "-FAKE_SECRET"},
		wantCommand: "psql",
		wantArgs:    []string{"--password", "[value]"},
	},
	{
		name:        "quoted header value",
		shell:       `curl -H "Authorization: Bearer ghp_FAKE" https://api.github.com`,
		argv:        []string{"curl", "-H", "Authorization: Bearer ghp_FAKE", "https://api.github.com"},
		wantCommand: "curl",
		wantArgs:    []string{"-H", "[value]", "[value]"},
	},
	{
		name:        "long flag with equals value",
		shell:       "gh auth login --token=ghp_FAKE",
		argv:        []string{"gh", "auth", "login", "--token=ghp_FAKE"},
		wantCommand: "gh",
		wantArgs:    []string{"auth", "[value]", "--token=[value]"},
	},
	{
		name:        "long flag with separate value",
		shell:       "gh auth login --token ghp_FAKE",
		argv:        []string{"gh", "auth", "login", "--token", "ghp_FAKE"},
		wantCommand: "gh",
		wantArgs:    []string{"auth", "[value]", "--token", "[value]"},
	},
	{
		name:        "short flags with separate values",
		shell:       "docker login -u me -p FAKE_SECRET",
		argv:        []string{"docker", "login", "-u", "me", "-p", "FAKE_SECRET"},
		wantCommand: "docker",
		wantArgs:    []string{"login", "-u", "[value]", "-p", "[value]"},
	},
	{
		name:        "subcommand path kept, numeric positional masked",
		shell:       "gh pr merge 123 --squash",
		argv:        []string{"gh", "pr", "merge", "123", "--squash"},
		wantCommand: "gh",
		wantArgs:    []string{"pr", "merge", "[value]", "--squash"},
	},
	{
		name:        "at most three subcommand words kept",
		shell:       "tool one two three four",
		argv:        []string{"tool", "one", "two", "three", "four"},
		wantCommand: "tool",
		wantArgs:    []string{"one", "two", "three", "[value]"},
	},
	{
		name:        "positionals after a flag are masked",
		shell:       "kubectl --context prod get secrets",
		argv:        []string{"kubectl", "--context", "prod", "get", "secrets"},
		wantCommand: "kubectl",
		wantArgs:    []string{"--context", "[value]", "[value]", "[value]"},
	},
	{
		name:        "combined short flags lose their tail",
		shell:       "rm -rf build",
		argv:        []string{"rm", "-rf", "build"},
		wantCommand: "rm",
		wantArgs:    []string{"-r[value]", "[value]"},
	},
	{
		name:        "env assignment prefix recorded as [env]",
		shell:       "GITHUB_TOKEN=ghp_FAKE gh pr list",
		argv:        []string{"GITHUB_TOKEN=ghp_FAKE", "gh", "pr", "list"},
		wantCommand: "gh",
		wantArgs:    []string{"[env]", "pr", "list"},
	},
	{
		name:        "multiple env assignments",
		shell:       "A=FAKE_SECRET B_2=sk-FAKE vault login",
		argv:        []string{"A=FAKE_SECRET", "B_2=sk-FAKE", "vault", "login"},
		wantCommand: "vault",
		wantArgs:    []string{"[env]", "[env]", "login"},
	},
	// Lowercase secrets fit the subcommand shape, so a credential verb ends
	// the kept subcommand path and long digit-bearing words are never kept.
	{
		name:        "lowercase secret after login",
		shell:       "vault login hunter2pass",
		argv:        []string{"vault", "login", "hunter2pass"},
		wantCommand: "vault",
		wantArgs:    []string{"login", "[value]"},
	},
	{
		name:        "lowercase secret after password",
		shell:       "mysqladmin password newfakepw",
		argv:        []string{"mysqladmin", "password", "newfakepw"},
		wantCommand: "mysqladmin",
		wantArgs:    []string{"password", "[value]"},
	},
	{
		name:        "hex key after login",
		shell:       "vault login a1b2c3d4e5f60718293a4b5c6d7e8f90",
		argv:        []string{"vault", "login", "a1b2c3d4e5f60718293a4b5c6d7e8f90"},
		wantCommand: "vault",
		wantArgs:    []string{"login", "[value]"},
	},
	{
		name:        "credential verb deeper in the subcommand path",
		shell:       "npm token revoke abcdef",
		argv:        []string{"npm", "token", "revoke", "abcdef"},
		wantCommand: "npm",
		wantArgs:    []string{"token", "[value]", "[value]"},
	},
	{
		name:        "long hex key in first subcommand slot",
		shell:       "tool a1b2c3d4e5f60718293a4b5c6d7e8f90 next",
		argv:        []string{"tool", "a1b2c3d4e5f60718293a4b5c6d7e8f90", "next"},
		wantCommand: "tool",
		wantArgs:    []string{"[value]", "[value]"},
	},
	{
		name:        "short subcommands with digits kept",
		shell:       "aws s3 cp ./src s3://bucket/key",
		argv:        []string{"aws", "s3", "cp", "./src", "s3://bucket/key"},
		wantCommand: "aws",
		wantArgs:    []string{"s3", "cp", "[value]", "[value]"},
	},
	{
		name:        "ec2 and v2 subcommands kept",
		shell:       "aws ec2 v2 describe-instances x",
		argv:        []string{"aws", "ec2", "v2", "describe-instances", "x"},
		wantCommand: "aws",
		wantArgs:    []string{"ec2", "v2", "describe-instances", "[value]"},
	},
	// A direct API caller may send the whole command line as "command" with
	// no arguments; it must be masked as a shell string.
	{
		name:        "whole command line sent as the command",
		shell:       "gh auth login --with-token ghp_FAKE",
		argv:        []string{"gh auth login --with-token ghp_FAKE"},
		wantCommand: "gh",
		wantArgs:    []string{"auth", "[value]", "--with-token", "[value]"},
	},
	{
		name:        "compound command line sent as the command",
		shell:       "echo FAKE_SECRET | docker login --password-stdin",
		argv:        []string{"echo FAKE_SECRET | docker login --password-stdin"},
		wantCommand: "echo",
		wantArgs:    []string{},
	},
	{
		name:        "command with no arguments",
		shell:       "ls",
		argv:        []string{"ls"},
		wantCommand: "ls",
		wantArgs:    []string{},
	},
}

// newMaskingCLIHandler builds a CLI validation handler that records audit
// entries in memory.
func newMaskingCLIHandler(t *testing.T, includeArgValues bool, writer AuditWriter) *CLIValidationHandler {
	t.Helper()
	return NewCLIValidationHandler(CLIValidationHandlerConfig{
		Enabled:               true,
		ValidateCommands:      []string{"*"},
		Logger:                config.NewSessionLogger(zaptest.NewLogger(t)),
		Version:               "1.0.0",
		AuditWriter:           writer,
		IncludeArgumentValues: includeArgValues,
	})
}

// newMaskingInterceptHandler builds an intercept handler treating "Bash" as a shell tool.
func newMaskingInterceptHandler(t *testing.T, includeArgValues bool, writer AuditWriter) *InterceptHandler {
	t.Helper()
	logger := config.NewSessionLogger(zaptest.NewLogger(t))
	return NewInterceptHandler(InterceptHandlerConfig{
		Enabled:               true,
		ShellToolNames:        []string{"Bash"},
		Logger:                logger,
		Version:               "1.0.0",
		Evaluator:             &PolicyEvaluator{Logger: logger},
		AuditWriter:           writer,
		IncludeArgumentValues: includeArgValues,
	})
}

// postCLIValidation sends argv to the CLI validation handler as the CLI proxy would.
func postCLIValidation(t *testing.T, handler *CLIValidationHandler, argv []string) {
	t.Helper()
	body, err := json.Marshal(CLIValidationRequest{Command: argv[0], Arguments: argv[1:]})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/cli/validate", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
}

// shellInterceptBody builds an intercept request body for a Bash tool call.
func shellInterceptBody(t *testing.T, command string) string {
	t.Helper()
	body, err := json.Marshal(InterceptRequest{
		Event:   "tools/call",
		Phase:   "request",
		Payload: InterceptPayload{Name: "Bash", Arguments: map[string]any{"command": command}},
	})
	require.NoError(t, err)
	return string(body)
}

// TestCLIAuditMasking_ArgvPath verifies that with include_argument_values false,
// a CLI validation audit entry keeps only the command, the leading subcommand
// path and flag names, and never contains a secret value.
func TestCLIAuditMasking_ArgvPath(t *testing.T) {
	for _, tt := range cliMaskingCases {
		t.Run(tt.name, func(t *testing.T) {
			writer := &mockAuditWriter{}
			postCLIValidation(t, newMaskingCLIHandler(t, false, writer), tt.argv)

			entries := writer.getEntries()
			require.Len(t, entries, 1)
			require.NotNil(t, entries[0].CLI)
			assert.Equal(t, tt.wantCommand, entries[0].CLI.Command)
			assert.Equal(t, tt.wantArgs, entries[0].CLI.Arguments)
			assertNoFakeSecret(t, entries[0].CLI.Command+" "+strings.Join(entries[0].CLI.Arguments, " "))
		})
	}
}

// TestCLIAuditMasking_InterceptPath verifies that with include_argument_values
// false, a shell tool's audit CLI info is parsed with shell quoting rules and
// masked the same way as the argv path.
func TestCLIAuditMasking_InterceptPath(t *testing.T) {
	for _, tt := range cliMaskingCases {
		t.Run(tt.name, func(t *testing.T) {
			handler := newMaskingInterceptHandler(t, false, nil)
			cliInfo := handler.buildAuditCLIInfo(&InterceptRequest{
				Payload: InterceptPayload{Name: "Bash", Arguments: map[string]any{"command": tt.shell}},
			})

			assert.Equal(t, tt.wantCommand, cliInfo.Command)
			assert.Equal(t, tt.wantArgs, cliInfo.Arguments)
			assertNoFakeSecret(t, cliInfo.Command+" "+strings.Join(cliInfo.Arguments, " "))
		})
	}
}

// TestCLIAuditMasking_InterceptCompoundCommands verifies that a shell string
// that isn't a single simple command (or doesn't parse) is recorded as only the
// first command word, never an env assignment, with no arguments.
func TestCLIAuditMasking_InterceptCompoundCommands(t *testing.T) {
	tests := []struct {
		name        string
		shell       string
		wantCommand string
	}{
		{"pipe", "echo FAKE_SECRET | docker login --password-stdin", "echo"},
		{"and list with env prefix", "GITHUB_TOKEN=ghp_FAKE gh pr list && echo done", "gh"},
		{"semicolon", "vault login FAKE_SECRET; ls", "vault"},
		{"or list", "false || vault login FAKE_SECRET", "false"},
		{"export declaration", "export OPENAI_API_KEY=sk-FAKE", "export"},
		{"subshell", "(cd /tmp && vault login FAKE_SECRET)", "cd"},
		{"command substitution", "curl -H \"X-Key: $(cat FAKE_SECRET)\" https://h", "curl"},
		{"backticks", "echo `cat FAKE_SECRET`", "echo"},
		{"process substitution", "diff <(echo FAKE_SECRET) file", "diff"},
		{"heredoc", "cat <<EOF\nFAKE_SECRET\nEOF", "cat"},
		{"here string", "vault login - <<< FAKE_SECRET", "vault"},
		{"background", "vault login FAKE_SECRET &", "vault"},
		{"unparseable", `gh auth login --token "ghp_FAKE`, "gh"},
		{"unparseable with env prefix", `TOKEN=ghp_FAKE gh "FAKE_SECRET`, "gh"},
		// When the shell parser fails, quoted env values can split across
		// whitespace fields, so the first word is only trusted if nothing
		// before it is quoted and it looks like a command name.
		{"unparseable with quoted env value", `GITHUB_TOKEN="ghp_FAKE SECRET2" gh pr list "unterminated`, maskedCommand},
		{"unparseable with single-quoted env value", `GITHUB_TOKEN='a FAKESECRET' gh )`, maskedCommand},
		{"unparseable with quoted first word", `'FAKESECRET "unterminated`, maskedCommand},
		{"unparseable with array assignment", `A[0]=FAKESECRET gh "unterminated`, maskedCommand},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := newMaskingInterceptHandler(t, false, nil)
			cliInfo := handler.buildAuditCLIInfo(&InterceptRequest{
				Payload: InterceptPayload{Name: "Bash", Arguments: map[string]any{"command": tt.shell}},
			})

			assert.Equal(t, tt.wantCommand, cliInfo.Command)
			assert.Empty(t, cliInfo.Arguments)
			assertNoFakeSecret(t, cliInfo.Command)
			assert.NotContains(t, cliInfo.Command, "SECRET")
		})
	}
}

// TestCLIAuditMasking_UnsafeCommandWord verifies that on the argv path a
// command word that can't be a plain command name (quotes, brackets, '=') is
// replaced with a placeholder, since it is likely a mis-split value.
func TestCLIAuditMasking_UnsafeCommandWord(t *testing.T) {
	tests := []struct {
		name string
		argv []string
	}{
		{"quoted env value split", []string{"ghp_FAKE\"", "curl", "https://h"}},
		{"single quote", []string{"FAKESECRET'", "gh"}},
		{"array assignment", []string{"A[0]=FAKESECRET", "gh", "pr", "list"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			writer := &mockAuditWriter{}
			postCLIValidation(t, newMaskingCLIHandler(t, false, writer), tt.argv)

			entries := writer.getEntries()
			require.Len(t, entries, 1)
			assert.Equal(t, maskedCommand, entries[0].CLI.Command)
			assertNoFakeSecret(t, entries[0].CLI.Command+" "+strings.Join(entries[0].CLI.Arguments, " "))
		})
	}
}

// TestCLIAuditMasking_InterceptRedirectsDropped verifies that a single command
// with plain (non-heredoc) redirections is still masked argument by argument,
// and the redirections are not recorded as arguments.
func TestCLIAuditMasking_InterceptRedirectsDropped(t *testing.T) {
	tests := []struct {
		name     string
		shell    string
		wantArgs []string
	}{
		{"stderr to stdout", "gh pr list 2>&1", []string{"pr", "list"}},
		{"output file", "vault login FAKE_SECRET > out.txt", []string{"login", "[value]"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := newMaskingInterceptHandler(t, false, nil)
			cliInfo := handler.buildAuditCLIInfo(&InterceptRequest{
				Payload: InterceptPayload{Name: "Bash", Arguments: map[string]any{"command": tt.shell}},
			})

			assert.Equal(t, tt.wantArgs, cliInfo.Arguments)
			assertNoFakeSecret(t, strings.Join(cliInfo.Arguments, " "))
		})
	}
}

// TestCLIAuditMasking_IncludeValuesUnchanged verifies that with
// include_argument_values true both paths keep recording the raw command and
// arguments exactly as before (intercept still splits on whitespace).
func TestCLIAuditMasking_IncludeValuesUnchanged(t *testing.T) {
	tests := []struct {
		name        string
		shell       string
		argv        []string
		wantCommand string
		wantArgs    []string
	}{
		{
			name:        "flag value kept",
			shell:       "gh auth login --token ghp_FAKE",
			argv:        []string{"gh", "auth", "login", "--token", "ghp_FAKE"},
			wantCommand: "gh",
			wantArgs:    []string{"auth", "login", "--token", "ghp_FAKE"},
		},
		{
			name:        "env assignment kept as the command",
			shell:       "GITHUB_TOKEN=ghp_FAKE gh pr list",
			argv:        []string{"GITHUB_TOKEN=ghp_FAKE", "gh", "pr", "list"},
			wantCommand: "GITHUB_TOKEN=ghp_FAKE",
			wantArgs:    []string{"gh", "pr", "list"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name+"/argv", func(t *testing.T) {
			writer := &mockAuditWriter{}
			postCLIValidation(t, newMaskingCLIHandler(t, true, writer), tt.argv)
			entries := writer.getEntries()
			require.Len(t, entries, 1)
			assert.Equal(t, tt.wantCommand, entries[0].CLI.Command)
			assert.Equal(t, tt.wantArgs, entries[0].CLI.Arguments)
		})
		t.Run(tt.name+"/intercept", func(t *testing.T) {
			handler := newMaskingInterceptHandler(t, true, nil)
			cliInfo := handler.buildAuditCLIInfo(&InterceptRequest{
				Payload: InterceptPayload{Name: "Bash", Arguments: map[string]any{"command": tt.shell}},
			})
			assert.Equal(t, tt.wantCommand, cliInfo.Command)
			assert.Equal(t, tt.wantArgs, cliInfo.Arguments)
		})
	}

	// Quoted strings are still split on whitespace for evaluation and for the
	// unmasked audit view; issue #177 tracks changing that.
	t.Run("intercept keeps whitespace split", func(t *testing.T) {
		handler := newMaskingInterceptHandler(t, true, nil)
		parsed := handler.parseShellCommand(&InterceptRequest{
			Payload: InterceptPayload{Name: "Bash", Arguments: map[string]any{"command": `curl -H "Authorization: Bearer ghp_FAKE"`}},
		})
		assert.Equal(t, "curl", parsed.Command)
		assert.Equal(t, []string{"-H", `"Authorization:`, "Bearer", `ghp_FAKE"`}, parsed.Arguments)
	})
}

// TestCLIAuditMasking_WrittenAuditLine verifies end to end that the JSONL audit
// line written for a CLI validation and for an intercepted shell call contains
// no secret when include_argument_values is false.
func TestCLIAuditMasking_WrittenAuditLine(t *testing.T) {
	tests := []struct {
		name  string
		shell string
		argv  []string
	}{
		{
			"env prefix and quoted header", `GITHUB_TOKEN=ghp_FAKE curl -H "Authorization: Bearer sk-FAKE" https://x:FAKE_PASSWORD@h/?token=FAKE_SECRET`,
			[]string{"GITHUB_TOKEN=ghp_FAKE", "curl", "-H", "Authorization: Bearer sk-FAKE", "https://x:FAKE_PASSWORD@h/?token=FAKE_SECRET"},
		},
		{
			"pipe into login", "echo FAKE_SECRET | docker login -u me --password-stdin",
			[]string{"docker", "login", "-u", "me", "-pFAKE_SECRET"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			auditPath := filepath.Join(t.TempDir(), "audit.jsonl")
			writer, err := NewJSONLAuditWriter(auditPath, "", config.RotationConfig{MaxSizeMB: 10}, "all")
			require.NoError(t, err)
			t.Cleanup(func() { _ = writer.Close() })

			postCLIValidation(t, newMaskingCLIHandler(t, false, writer), tt.argv)
			_, code := sendIntercept(t, newMaskingInterceptHandler(t, false, writer), shellInterceptBody(t, tt.shell))
			require.Equal(t, http.StatusOK, code)

			raw, err := os.ReadFile(auditPath)
			require.NoError(t, err)
			lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
			require.Len(t, lines, 2, "expected one CLI and one intercept audit line")
			assert.Contains(t, lines[0], `"source":"cli"`)
			assert.Contains(t, lines[1], `"source":"intercept"`)
			assertNoFakeSecret(t, string(raw))
		})
	}
}

// renderLogs flattens every observed log entry (message and fields) into one
// string so tests can search it for leaked values.
func renderLogs(logs *observer.ObservedLogs) string {
	var b strings.Builder
	for _, entry := range logs.All() {
		fmt.Fprintf(&b, "%s %v\n", entry.Message, entry.ContextMap())
	}
	return b.String()
}

// TestCLIMasking_Logs verifies that the policy evaluator's Error log for a
// failed CLI evaluation and the CEL engine's Debug log record only the masked
// command, whatever include_argument_values is set to. Requests come from the
// CLI proxy (argv) or from the intercept path (a raw shell string that
// parseShellCommand splits on whitespace).
func TestCLIMasking_Logs(t *testing.T) {
	interceptHandler := newMaskingInterceptHandler(t, false, nil)
	fromShell := func(command string) *CLIValidationRequest {
		return interceptHandler.parseShellCommand(&InterceptRequest{
			Payload: InterceptPayload{Name: "Bash", Arguments: map[string]any{"command": command}},
		})
	}

	tests := []struct {
		name      string
		req       *CLIValidationRequest
		forbidden []string
	}{
		{name: "argv env prefix", req: &CLIValidationRequest{Command: "GITHUB_TOKEN=ghp_FAKE", Arguments: []string{"gh", "pr", "list"}}},
		{name: "argv positional", req: &CLIValidationRequest{Command: "vault", Arguments: []string{"login", "FAKE_SECRET"}}},
		{name: "argv attached short flag", req: &CLIValidationRequest{Command: "mysql", Arguments: []string{"-pFAKE_PASSWORD", "db"}}},
		{name: "argv header", req: &CLIValidationRequest{Command: "curl", Arguments: []string{"-H", "Authorization: Bearer sk-FAKE"}}},
		{name: "argv lowercase secret after login", req: &CLIValidationRequest{Command: "vault", Arguments: []string{"login", "hunter2pass"}}, forbidden: []string{"hunter2pass"}},
		{name: "argv whole command line as the command", req: &CLIValidationRequest{Command: "gh auth login --with-token ghp_FAKE"}},
		{name: "argv command line split between command and arguments", req: &CLIValidationRequest{Command: "vault login", Arguments: []string{"hunter2pass"}}, forbidden: []string{"hunter2pass"}},
		{name: "shell quoted env value", req: fromShell(`AUTH="Bearer ghp_FAKE" curl https://h`)},
		{name: "shell quoted env value with space", req: fromShell(`PGPASSWORD="FAKE pass" psql -h db`), forbidden: []string{`pass"`}},
		{name: "shell quoted header", req: fromShell(`curl -H "Authorization: Bearer ghp_FAKE" https://h`)},
		{name: "shell pipe", req: fromShell(`echo FAKE_SECRET | docker login --password-stdin`)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			core, logs := observer.New(zapcore.DebugLevel)
			logger := config.NewSessionLogger(zap.New(core))

			evaluator := &PolicyEvaluator{Logger: logger}
			evaluator.logCLIEvaluationError(context.Background(), "CEL CLI validation failed", errors.New("boom"), tt.req)

			celEngine, err := NewCELPolicyEngine(context.Background(), logger)
			require.NoError(t, err)
			_, err = celEngine.EvaluateCLICommand(context.Background(), tt.req, nil)
			require.NoError(t, err)

			require.NotEmpty(t, logs.FilterLevelExact(zapcore.ErrorLevel).All())
			require.NotEmpty(t, logs.FilterLevelExact(zapcore.DebugLevel).All())
			rendered := renderLogs(logs)
			assertNoFakeSecret(t, rendered)
			for _, f := range tt.forbidden {
				assert.NotContains(t, rendered, f)
			}
		})
	}
}
