package config

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"

	"github.com/spf13/viper"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"gopkg.in/natefinch/lumberjack.v2"
	"gopkg.in/yaml.v3"
)

// ServerType represents the type of server to run
type ServerType string

const (
	ServerTypeSTDIO ServerType = "stdio" // Spawns a process and communicates via stdin/stdout
	ServerTypeHTTP  ServerType = "http"  // Standard HTTP requests/responses
	ServerTypeSSE   ServerType = "sse"   // Server-Sent Events for streaming connections
)

// PolicyAction represents the action to take when a policy matches
type PolicyAction string

const (
	PolicyActionAllow  PolicyAction = "allow"  // Explicitly allow the request; other enabled rules in the phase still run
	PolicyActionDeny   PolicyAction = "deny"   // Block the request (when the rule's mode is "enforce"); first enabled deny ends the phase
	PolicyActionRedact PolicyAction = "redact" // Modify the response content rather than blocking it (response rules only)
)

// PolicyMode represents the execution mode for a policy or policy group.
// Valid values: "audit_only" (log but don't block) or "enforce" (rules can block).
type PolicyMode string

const (
	PolicyModeAuditOnly PolicyMode = "audit_only" // Policy executes and is recorded, but doesn't affect final result
	PolicyModeEnforce   PolicyMode = "enforce"    // Policy executes and can block requests
)

// IsValid returns true if the PolicyMode is a recognized value.
func (m PolicyMode) IsValid() bool {
	return m == PolicyModeAuditOnly || m == PolicyModeEnforce
}

// Validate returns an error unless the mode is empty (the default applies later),
// "audit_only" or "enforce". The gateway's config validation and the rules file
// loaders, which the policy test runner also uses, share this message.
func (m PolicyMode) Validate() error {
	if m == "" || m.IsValid() {
		return nil
	}
	return errors.New(invalidPolicyModeMessage(m))
}

// invalidPolicyModeMessage is the one wording for a rejected mode, used by
// Validate and by config validation, which also rejects an unnormalized empty mode.
func invalidPolicyModeMessage(m PolicyMode) string {
	return fmt.Sprintf("invalid policy mode %q (must be %q or %q)", string(m), PolicyModeAuditOnly, PolicyModeEnforce)
}

// validateRuleMode checks the mode of one rule read from a rules file and names
// the file and the rule in the error, so a typo fails loading instead of the
// rule silently enforcing.
func validateRuleMode(path string, index int, name string, mode PolicyMode) error {
	if err := mode.Validate(); err != nil {
		return fmt.Errorf("%s: rules[%d] (%s): %w", path, index, name, err)
	}
	return nil
}

// Normalize returns the canonical form of the PolicyMode.
// Empty string (Go zero value for unset fields) is normalized to the given default.
func (m PolicyMode) Normalize(defaultMode PolicyMode) PolicyMode {
	if m == "" {
		return defaultMode
	}
	return m
}

// IsAuditOnly returns true if the mode is audit_only
func (m PolicyMode) IsAuditOnly() bool {
	return m == PolicyModeAuditOnly
}

// normalizePolicyModes resolves empty (unset) policy modes to their correct defaults.
// Top-level phase modes default to audit_only so that omitting mode from a config file
// matches the shipped defaults. Per-rule modes default to enforce so that individual
// rules block by default when the top-level phase mode allows it.
// Called during config loading before validation.
func normalizePolicyModes(cfg *Config) {
	// Top-level phase modes: default to audit_only (matches embedded defaults YAML)
	cfg.RequestValidation.CEL.Mode = cfg.RequestValidation.CEL.Mode.Normalize(PolicyModeAuditOnly)
	cfg.RequestValidation.AI.Mode = cfg.RequestValidation.AI.Mode.Normalize(PolicyModeAuditOnly)
	cfg.ResponseValidation.CEL.Mode = cfg.ResponseValidation.CEL.Mode.Normalize(PolicyModeAuditOnly)
	cfg.ResponseValidation.AI.Mode = cfg.ResponseValidation.AI.Mode.Normalize(PolicyModeAuditOnly)

	// Per-rule modes: default to enforce (rules block when top-level allows it)
	for i := range cfg.RequestValidation.CEL.Rules {
		cfg.RequestValidation.CEL.Rules[i].Mode = cfg.RequestValidation.CEL.Rules[i].Mode.Normalize(PolicyModeEnforce)
	}
	for i := range cfg.RequestValidation.AI.Rules {
		cfg.RequestValidation.AI.Rules[i].Mode = cfg.RequestValidation.AI.Rules[i].Mode.Normalize(PolicyModeEnforce)
	}
	for i := range cfg.ResponseValidation.CEL.Rules {
		cfg.ResponseValidation.CEL.Rules[i].Mode = cfg.ResponseValidation.CEL.Rules[i].Mode.Normalize(PolicyModeEnforce)
	}
	for i := range cfg.ResponseValidation.AI.Rules {
		cfg.ResponseValidation.AI.Rules[i].Mode = cfg.ResponseValidation.AI.Rules[i].Mode.Normalize(PolicyModeEnforce)
	}
}

// RotationConfig contains log rotation settings for both logger and audit
type RotationConfig struct {
	MaxSizeMB  int  `mapstructure:"max_size_mb"`  // Max size in MB before rotation (default: 100)
	MaxBackups int  `mapstructure:"max_backups"`  // Max number of rotated files to keep (default: 5)
	MaxAgeDays int  `mapstructure:"max_age_days"` // Max days before deleting rotated files (default: 180, 0 = no limit)
	Compress   bool `mapstructure:"compress"`     // Gzip compress rotated files (default: true)
}

// newLumberjackLogger creates a lumberjack logger with the given rotation config
func newLumberjackLogger(path string, rotationCfg RotationConfig) io.WriteCloser {
	return &lumberjack.Logger{
		Filename:   path,
		MaxSize:    rotationCfg.MaxSizeMB,
		MaxBackups: rotationCfg.MaxBackups,
		MaxAge:     rotationCfg.MaxAgeDays,
		Compress:   rotationCfg.Compress,
	}
}

// ResolvePolicyMode determines the effective mode for a rule.
// Top-level audit_only applies to all rules. Per-rule audit_only is additive.
//
// Resolution logic:
//  1. If top-level mode is audit_only, rule is audit_only
//  2. If rule mode is audit_only, rule is audit_only
//  3. Otherwise, rule can block (mode is enforce)
func ResolvePolicyMode(topLevelMode PolicyMode, ruleMode PolicyMode) PolicyMode {
	if topLevelMode == PolicyModeAuditOnly {
		return PolicyModeAuditOnly
	}
	if ruleMode == PolicyModeAuditOnly {
		return PolicyModeAuditOnly
	}
	return PolicyModeEnforce
}

// Config represents the application configuration
type Config struct {
	// Server configuration
	Server struct {
		Type       ServerType `mapstructure:"type"` // stdio, http, sse
		ListenAddr string     `mapstructure:"listen_addr"`
		// TrustedProxies is a list of IP addresses, IPv6 addresses, or CIDR blocks
		// that are trusted to provide accurate X-Forwarded-For headers.
		// When configured, only the rightmost IP in X-Forwarded-For that is NOT a trusted proxy
		// will be used as the client IP (this is the most secure approach).
		// If empty or not set, all proxies are trusted and the leftmost (first) IP is used.
		// Examples: ["10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "::1", "fc00::/7"]
		TrustedProxies []string `mapstructure:"trusted_proxies"`
		// SessionTimeoutMinutes is the idle timeout for sessions in minutes.
		// Sessions inactive for longer than this will be cleaned up.
		// Default: 30 minutes. Set to 0 to disable session timeout (not recommended).
		SessionTimeoutMinutes int `mapstructure:"session_timeout_minutes"`
	} `mapstructure:"server"`

	// Global validation settings that apply to all validation phases
	Validation struct {
		MaxBlockingMs       int `mapstructure:"max_blocking_ms"`        // Max cumulative time to block request waiting for decisions across all phases (default: 90000ms)
		MaxRuleEvaluationMs int `mapstructure:"max_rule_evaluation_ms"` // Max time for any single rule to complete (default: 45000ms)
		// AI settings shared by all AI-powered validation (request, response) and AI tools (audit report)
		AI struct {
			Provider    string            `mapstructure:"provider"`     // AI provider: openai, openai_compatible, anthropic (default: openai)
			Endpoint    string            `mapstructure:"endpoint"`     // API endpoint (required for openai_compatible, optional for others)
			Model       string            `mapstructure:"model"`        // Model to use for AI validation
			APIKey      string            `mapstructure:"api_key"`      // API key for AI endpoint
			Parameters  map[string]any    `mapstructure:"parameters"`   // Provider-specific parameters (e.g., max_tokens, temperature)
			QueryParams map[string]string `mapstructure:"query_params"` // URL query parameters (e.g., api-version for Azure)
			Headers     map[string]string `mapstructure:"headers"`      // Additional HTTP headers
		} `mapstructure:"ai"`
	} `mapstructure:"validation"`

	// Request validation configuration (CEL and AI)
	RequestValidation RequestValidationConfig `mapstructure:"request_validation"`

	// Response validation configuration (CEL and AI)
	ResponseValidation ResponseValidationConfig `mapstructure:"response_validation"`

	// CLIRequestValidation configures validation of CLI commands via REST API.
	CLIRequestValidation CLIRequestValidationConfig `mapstructure:"cli_request_validation"`

	// Intercept configures the /api/v1/intercept endpoint for agent hook scripts.
	Intercept InterceptConfig `mapstructure:"intercept"`

	// Downstream MCP servers configuration
	DownstreamMCPServers map[string]ClientConfig `mapstructure:"downstream_mcp_servers"`

	// Audit configuration
	Audit AuditConfig `mapstructure:"audit"`

	// Logger configuration (application logs)
	Logger struct {
		Level string `mapstructure:"level"`
		Path  string `mapstructure:"path"` // Default: stderr, or filename (resolved in log-dir)

		// Log rotation settings (only applicable when path is a filename)
		Rotation RotationConfig `mapstructure:"rotation"`
	} `mapstructure:"logger"`

	// NativeTools configuration for gateway-native tools
	NativeTools struct {
		AuditLog struct {
			Enabled    bool `mapstructure:"enabled"`
			MaxEntries int  `mapstructure:"max_entries"`
		} `mapstructure:"audit_log"`

		AuditReport struct {
			Enabled        bool   `mapstructure:"enabled"`
			MaxEntries     int    `mapstructure:"max_entries"`
			TimeoutSeconds int    `mapstructure:"timeout_seconds"` // Timeout for AI API call (default: 180, range: 30-300)
			SystemPrompt   string `mapstructure:"system_prompt"`
		} `mapstructure:"audit_report"`

		ListServers struct {
			Enabled bool `mapstructure:"enabled"`
		} `mapstructure:"list_servers"`

		ListSessions struct {
			Enabled bool `mapstructure:"enabled"`
		} `mapstructure:"list_sessions"`
	} `mapstructure:"native_tools"`
}

// ClientConfig represents configuration for a single MCP client
type ClientConfig struct {
	Type          string   `mapstructure:"type"` // stdio, sse, http
	DownstreamURL string   `mapstructure:"downstream_url"`
	URL           string   `mapstructure:"url"` // Alias for downstream_url
	Command       string   `mapstructure:"command"`
	CommandArgs   []string `mapstructure:"command_args"`
	Args          []string `mapstructure:"args"` // Alias for command_args

	// Env sets environment variables for a stdio server's process. The process
	// gets only these plus a small set of basics (PATH, HOME, ...), never the
	// gateway's whole environment, which can hold API keys. Values support
	// ${VAR} substitution to pass a gateway variable through.
	Env map[string]string `mapstructure:"env"`

	// AllowCrossOriginRedirects lets HTTP/SSE clients follow redirects to a
	// different scheme, host or port. Off by default because a redirect would
	// carry configured headers to the new host and can point the gateway at
	// internal addresses. Enable only for downstream servers you trust.
	AllowCrossOriginRedirects bool `mapstructure:"allow_cross_origin_redirects"`

	// ExposePrompts and ExposeResources control whether this server's prompts
	// and its resources and resource templates are offered to agents. Both
	// default to true. Prompt gets and resource reads are written to the
	// audit log but are NOT checked by request or response policy, so a
	// deny-everything rule does not stop them. Set these to false to hide
	// them from prompts/list and resources/list; a direct get or read of a
	// hidden item fails as unknown. Pass-through servers never expose prompts
	// or resources today, so these have no effect on them.
	ExposePrompts   *bool `mapstructure:"expose_prompts"`
	ExposeResources *bool `mapstructure:"expose_resources"`

	// Initialization configuration for stdio clients
	StartupTimeoutMs      int `mapstructure:"startup_timeout_ms"`     // Timeout for process startup (default: 30000ms)
	InitializationRetries int `mapstructure:"initialization_retries"` // Number of retry attempts (default: 5)
	RetryDelayMs          int `mapstructure:"retry_delay_ms"`         // Base delay between retries (default: 100ms)

	// Capability discovery configuration
	CapabilityDiscoveryDelayMs int `mapstructure:"capability_discovery_delay_ms"` // Delay before discovering capabilities (default: 1000ms for stdio, 0 for others)
	CapabilityDiscoveryRetries int `mapstructure:"capability_discovery_retries"`  // Retries for empty capability lists (default: 3)
	CapabilityRetryDelayMs     int `mapstructure:"capability_retry_delay_ms"`     // Delay between capability retries (default: 500ms)

	SSEConfig struct {
		Headers map[string]string `mapstructure:"headers"`
	} `mapstructure:"sse"`
	HTTPConfig struct {
		Headers map[string]string `mapstructure:"headers"`
	} `mapstructure:"http"`

	// Pass-through authentication configuration
	Auth struct {
		PassThrough struct {
			Enabled bool `mapstructure:"enabled"`

			// HTTP/SSE: List of header mappings
			Headers []CredentialMapping `mapstructure:"headers"`
		} `mapstructure:"pass_through"`
	} `mapstructure:"auth"`
}

// ExposesPrompts reports whether this server's prompts are offered to
// agents. Unset means true, the default.
func (c ClientConfig) ExposesPrompts() bool {
	return c.ExposePrompts == nil || *c.ExposePrompts
}

// ExposesResources reports whether this server's resources and resource
// templates are offered to agents. Unset means true, the default.
func (c ClientConfig) ExposesResources() bool {
	return c.ExposeResources == nil || *c.ExposeResources
}

func boolPtr(v bool) *bool { return &v }

// CredentialMapping defines how to map a credential from incoming headers to downstream
type CredentialMapping struct {
	SourceHeader string `mapstructure:"source_header"` // Incoming HTTP header name to extract credential from (e.g., "X-GitHub-Token")
	TargetHeader string `mapstructure:"target_header"` // Downstream HTTP header name (e.g., "Authorization"). Also used as session storage key.
	Format       string `mapstructure:"format"`        // Optional. Template for value formatting. Use {value} placeholder. Default: "{value}" (raw value passthrough). Examples: "Bearer {value}", "sha256={value}"
}

// Policy represents a single deterministic policy rule (uses CEL expressions internally)
type Policy struct {
	Name        string `mapstructure:"name" yaml:"name"`
	Description string `mapstructure:"description" yaml:"description"`
	// Expression is the CEL expression field predating the mcp_expression/cli_expression
	// split introduced in v1.1.0. New configs should use MCPExpression and/or CLIExpression
	// instead. At load time, if MCPExpression is empty, Expression is used as a fallback
	// for MCP validation.
	Expression string `mapstructure:"expression" yaml:"expression"`
	// MCPExpression is the CEL expression used for MCP tool call validation.
	// If empty and Expression is set, Expression is used as fallback.
	MCPExpression string `mapstructure:"mcp_expression" yaml:"mcp_expression"`
	// CLIExpression is the CEL expression used for CLI command validation.
	// This expression has access to different context variables than MCPExpression.
	CLIExpression string       `mapstructure:"cli_expression" yaml:"cli_expression"`
	Action        PolicyAction `mapstructure:"action" yaml:"action"` // allow or deny
	Message       string       `mapstructure:"message" yaml:"message"`
	Enabled       *bool        `mapstructure:"enabled" yaml:"enabled"` // Whether this rule runs (default: true)
	Mode          PolicyMode   `mapstructure:"mode" yaml:"mode"`       // "audit_only" or "enforce" (default: follows top-level)
}

// IsEnabled returns whether this policy is enabled (defaults to true if not set)
func (p *Policy) IsEnabled() bool {
	if p.Enabled == nil {
		return true
	}
	return *p.Enabled
}

// AIPolicy represents a single AI policy rule
type AIPolicy struct {
	Name        string       `mapstructure:"name"`
	Description string       `mapstructure:"description"`
	Prompt      string       `mapstructure:"prompt"`
	Action      PolicyAction `mapstructure:"action"` // allow or deny
	Message     string       `mapstructure:"message"`
	Enabled     *bool        `mapstructure:"enabled"` // Whether this rule runs (default: true)
	Mode        PolicyMode   `mapstructure:"mode"`    // "audit_only" or "enforce" (default: follows top-level)
}

// IsEnabled returns whether this policy is enabled (defaults to true if not set)
func (p *AIPolicy) IsEnabled() bool {
	if p.Enabled == nil {
		return true
	}
	return *p.Enabled
}

// ResponsePolicy represents a single deterministic response policy rule (uses CEL expressions internally)
type ResponsePolicy struct {
	Name                 string       `mapstructure:"name" yaml:"name"`
	Description          string       `mapstructure:"description" yaml:"description"`
	Expression           string       `mapstructure:"expression" yaml:"expression"`
	Action               PolicyAction `mapstructure:"action" yaml:"action"` // allow, deny, or redact
	Message              string       `mapstructure:"message" yaml:"message"`
	RedactionPattern     string       `mapstructure:"redaction_pattern" yaml:"redaction_pattern"`
	RedactionReplacement string       `mapstructure:"redaction_replacement" yaml:"redaction_replacement"`
	Enabled              *bool        `mapstructure:"enabled" yaml:"enabled"` // Whether this rule runs (default: true)
	Mode                 PolicyMode   `mapstructure:"mode" yaml:"mode"`       // "audit_only" or "enforce" (default: follows top-level)
}

// IsEnabled returns whether this policy is enabled (defaults to true if not set)
func (p *ResponsePolicy) IsEnabled() bool {
	if p.Enabled == nil {
		return true
	}
	return *p.Enabled
}

// AIResponsePolicy represents a single AI response policy rule
type AIResponsePolicy struct {
	Name        string       `mapstructure:"name"`
	Description string       `mapstructure:"description"`
	Prompt      string       `mapstructure:"prompt"`
	Action      PolicyAction `mapstructure:"action"` // allow, deny, or redact
	Message     string       `mapstructure:"message"`
	Enabled     *bool        `mapstructure:"enabled"` // Whether this rule runs (default: true)
	Mode        PolicyMode   `mapstructure:"mode"`    // "audit_only" or "enforce" (default: follows top-level)
}

// IsEnabled returns whether this policy is enabled (defaults to true if not set)
func (p *AIResponsePolicy) IsEnabled() bool {
	if p.Enabled == nil {
		return true
	}
	return *p.Enabled
}

// RequestValidationConfig contains all request validation settings (CEL and AI)
type RequestValidationConfig struct {
	CEL CELRequestValidationConfig `mapstructure:"cel"`
	AI  AIRequestValidationConfig  `mapstructure:"ai"`
}

// ResponseValidationConfig contains all response validation settings (CEL and AI)
type ResponseValidationConfig struct {
	CEL CELResponseValidationConfig `mapstructure:"cel"`
	AI  AIResponseValidationConfig  `mapstructure:"ai"`
}

// CELRequestValidationConfig for deterministic CEL-based request validation
type CELRequestValidationConfig struct {
	Enabled   bool       `mapstructure:"enabled"` // Whether this validation phase runs (default: true)
	Mode      PolicyMode `mapstructure:"mode"`    // "audit_only" or "enforce" (default: audit_only)
	RulesFile string     `mapstructure:"rules_file"`
	Rules     []Policy   `mapstructure:"rules"`
}

// AIRequestValidationConfig for AI-powered request validation
type AIRequestValidationConfig struct {
	Enabled   bool       `mapstructure:"enabled"` // Whether this validation phase runs (default: true)
	Mode      PolicyMode `mapstructure:"mode"`    // "audit_only" or "enforce" (default: audit_only)
	RulesFile string     `mapstructure:"rules_file"`
	Rules     []AIPolicy `mapstructure:"rules"`
}

// CELResponseValidationConfig for deterministic CEL-based response validation
type CELResponseValidationConfig struct {
	Enabled   bool             `mapstructure:"enabled"` // Whether this validation phase runs (default: false)
	Mode      PolicyMode       `mapstructure:"mode"`    // "audit_only" or "enforce" (default: audit_only)
	RulesFile string           `mapstructure:"rules_file"`
	Rules     []ResponsePolicy `mapstructure:"rules"`
}

// AIResponseValidationConfig for AI-powered response validation
type AIResponseValidationConfig struct {
	Enabled   bool               `mapstructure:"enabled"` // Whether this validation phase runs (default: false)
	Mode      PolicyMode         `mapstructure:"mode"`    // "audit_only" or "enforce" (default: audit_only)
	RulesFile string             `mapstructure:"rules_file"`
	Rules     []AIResponsePolicy `mapstructure:"rules"`
}

// AuditConfig contains audit log configuration.
type AuditConfig struct {
	Path   string `mapstructure:"path"`   // Default: maybedont-audit.log (resolved in log-dir), or stdout/stderr
	Filter string `mapstructure:"filter"` // "all" (default) or "deny_only"

	// Log rotation settings (only applicable when path is a filename)
	Rotation RotationConfig `mapstructure:"rotation"`

	// IncludeArgumentValues controls whether full argument values are included in audit entries.
	// When true (default), full argument values are included for forensic analysis.
	// When false, MCP tool calls record only param keys, prompt gets only argument names,
	// and resource reads the URI without its query string, fragment or userinfo. CLI
	// commands keep only the command, up to 3 leading lowercase subcommand words (e.g.
	// "gh pr merge") and flag names. Every other word becomes "[value]" ("--token=[value]",
	// "-p[value]"), leading NAME=value env assignments become "[env]", and a compound shell
	// command (pipes, lists, substitutions, heredocs, export) records only its first command
	// word. A command word that can't be trusted (unparseable quoting) is recorded as
	// "[command]". AI rule reasons in the audit log can quote the command and are not masked.
	IncludeArgumentValues *bool `mapstructure:"include_argument_values"`
}

// ShouldIncludeArgumentValues returns whether full argument values should be included in audit.
// Defaults to true if not explicitly configured.
func (c *AuditConfig) ShouldIncludeArgumentValues() bool {
	if c.IncludeArgumentValues == nil {
		return true // Default to including full values for forensic analysis
	}
	return *c.IncludeArgumentValues
}

// CLIRequestValidationConfig configures CLI command validation via REST API.
type CLIRequestValidationConfig struct {
	// Enabled controls whether the CLI validation endpoint is active.
	// When false, the /api/v1/cli/validate endpoint returns 400.
	Enabled bool `mapstructure:"enabled"`

	// ValidateCommands lists CLI executables that require validation.
	// Use "*" to validate all commands.
	// Empty list when enabled=true is a configuration error.
	ValidateCommands []string `mapstructure:"validate_commands"`
}

// InterceptConfig configures the /api/v1/intercept endpoint for agent hook scripts.
type InterceptConfig struct {
	// Enabled controls whether the intercept endpoint is active.
	// When false, the endpoint returns 400.
	Enabled bool `mapstructure:"enabled"`

	// ShellToolNames lists tool names that represent shell/CLI execution.
	// When a tool with one of these names is intercepted, the gateway parses
	// the command string and evaluates both cli_expression and mcp_expression.
	ShellToolNames []string `mapstructure:"shell_tool_names"`
}

// LoadPoliciesFromFile loads deterministic policies from a file
func LoadPoliciesFromFile(rulesFile string) ([]Policy, error) {
	if rulesFile == "" {
		return nil, nil
	}

	data, err := os.ReadFile(rulesFile)
	if err != nil {
		return nil, fmt.Errorf("error reading rules file: %w", err)
	}

	var policies struct {
		Rules []Policy `yaml:"rules"`
	}
	if err := yaml.Unmarshal(data, &policies); err != nil {
		return nil, fmt.Errorf("error unmarshaling rules: %w", err)
	}
	for i, rule := range policies.Rules {
		if err := validateRuleMode(rulesFile, i, rule.Name, rule.Mode); err != nil {
			return nil, err
		}
	}

	return policies.Rules, nil
}

// LoadAIPoliciesFromFile loads AI policies from a file
func LoadAIPoliciesFromFile(path string) ([]AIPolicy, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("error reading AI policies file: %w", err)
	}

	var policies struct {
		Rules []AIPolicy `yaml:"rules"`
	}
	if err := yaml.Unmarshal(data, &policies); err != nil {
		return nil, fmt.Errorf("error unmarshaling AI policies: %w", err)
	}

	// the action is optional, and default is deny.
	for i := range policies.Rules {
		if policies.Rules[i].Action == "" {
			policies.Rules[i].Action = PolicyActionDeny
		}
		if err := validateRuleMode(path, i, policies.Rules[i].Name, policies.Rules[i].Mode); err != nil {
			return nil, err
		}
	}

	return policies.Rules, nil
}

// LoadResponsePoliciesFromFile loads deterministic response policies from a file
func LoadResponsePoliciesFromFile(rulesFile string) ([]ResponsePolicy, error) {
	if rulesFile == "" {
		return nil, nil
	}

	data, err := os.ReadFile(rulesFile)
	if err != nil {
		return nil, fmt.Errorf("error reading response rules file: %w", err)
	}

	var policies struct {
		Rules []ResponsePolicy `yaml:"rules"`
	}
	if err := yaml.Unmarshal(data, &policies); err != nil {
		return nil, fmt.Errorf("error unmarshaling response rules: %w", err)
	}
	for i, rule := range policies.Rules {
		if err := validateRuleMode(rulesFile, i, rule.Name, rule.Mode); err != nil {
			return nil, err
		}
	}

	return policies.Rules, nil
}

// LoadAIResponsePoliciesFromFile loads AI response policies from a file
func LoadAIResponsePoliciesFromFile(path string) ([]AIResponsePolicy, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("error reading AI response policies file: %w", err)
	}

	var policies struct {
		Rules []AIResponsePolicy `yaml:"rules"`
	}
	if err := yaml.Unmarshal(data, &policies); err != nil {
		return nil, fmt.Errorf("error unmarshaling AI response policies: %w", err)
	}
	for i, rule := range policies.Rules {
		if err := validateRuleMode(path, i, rule.Name, rule.Mode); err != nil {
			return nil, err
		}
	}

	return policies.Rules, nil
}

// resolveRulesFilePath resolves a rules file path relative to the config directory
// If the path is empty or absolute, it returns the path as-is
// If the path is relative, it joins it with the config directory
func resolveRulesFilePath(rulesFile, configDir string) string {
	if rulesFile == "" {
		return ""
	}
	if filepath.IsAbs(rulesFile) {
		return rulesFile
	}
	return filepath.Join(configDir, rulesFile)
}

// applyEnvironmentOverrides walks through the config struct and overrides fields
// with values from environment variables using the specified prefix.
// For example, with envPrefix="MAYBE_DONT", validation.ai.api_key can be set via MAYBE_DONT_VALIDATION_AI_API_KEY.
// This provides a general mechanism for Docker/container deployments without hardcoding bindings.
//
// Supported types:
//   - string: set directly from env var value
//   - bool: parsed from "true"/"false" (case-insensitive)
//   - int, int64: parsed as base-10 integers
//   - float64: parsed as floating point numbers
//   - []string: parsed as comma-separated values (e.g., "a,b,c" -> ["a", "b", "c"])
//   - *bool: parsed like bool, sets pointer for optional/tri-state fields
//   - nested structs: recursively processed
func applyEnvironmentOverrides(v reflect.Value, t reflect.Type, pathPrefix string, envPrefix string) {
	if !v.IsValid() {
		return
	}

	switch v.Kind() {
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			field := v.Field(i)
			fieldType := t.Field(i)

			if !field.CanSet() {
				continue
			}

			// Get the mapstructure tag to determine the config key name
			tag := fieldType.Tag.Get("mapstructure")
			if tag == "" {
				continue
			}

			// Build the full path for this field
			var fullPath string
			if pathPrefix == "" {
				fullPath = tag
			} else {
				fullPath = pathPrefix + "_" + tag
			}

			envKey := envPrefix + "_" + strings.ToUpper(fullPath)
			envVal := os.Getenv(envKey)

			// Only process if environment variable is set
			if envVal == "" {
				// Still need to recurse into nested structs
				if field.Kind() == reflect.Struct {
					applyEnvironmentOverrides(field, fieldType.Type, fullPath, envPrefix)
				} else if field.Kind() == reflect.Ptr && !field.IsNil() {
					applyEnvironmentOverrides(field.Elem(), fieldType.Type.Elem(), fullPath, envPrefix)
				} else if field.Kind() == reflect.Map && field.Type() == reflect.TypeOf(map[string]any{}) {
					applyMapFromEnv(field, envKey)
				}
				continue
			}

			// Apply the environment variable based on field type
			switch field.Kind() {
			case reflect.String:
				field.SetString(envVal)

			case reflect.Bool:
				if boolVal, err := strconv.ParseBool(envVal); err == nil {
					field.SetBool(boolVal)
				} else {
					fmt.Fprintf(os.Stderr, "WARNING: ignoring invalid value %q for %s: %s\n", envVal, envKey, err)
				}

			case reflect.Int:
				if intVal, err := strconv.ParseInt(envVal, 10, 0); err == nil {
					field.SetInt(intVal)
				} else {
					fmt.Fprintf(os.Stderr, "WARNING: ignoring invalid value %q for %s: %s\n", envVal, envKey, err)
				}

			case reflect.Int64:
				if intVal, err := strconv.ParseInt(envVal, 10, 64); err == nil {
					field.SetInt(intVal)
				} else {
					fmt.Fprintf(os.Stderr, "WARNING: ignoring invalid value %q for %s: %s\n", envVal, envKey, err)
				}

			case reflect.Float64:
				if floatVal, err := strconv.ParseFloat(envVal, 64); err == nil {
					field.SetFloat(floatVal)
				} else {
					fmt.Fprintf(os.Stderr, "WARNING: ignoring invalid value %q for %s: %s\n", envVal, envKey, err)
				}

			case reflect.Slice:
				// Handle []string slices with comma-separated values
				if field.Type().Elem().Kind() == reflect.String {
					// Split by comma and trim whitespace from each element
					parts := strings.Split(envVal, ",")
					result := make([]string, 0, len(parts))
					for _, part := range parts {
						trimmed := strings.TrimSpace(part)
						if trimmed != "" {
							result = append(result, trimmed)
						}
					}
					field.Set(reflect.ValueOf(result))
				}

			case reflect.Ptr:
				// Handle pointer types (e.g., *bool for optional config fields)
				switch field.Type().Elem().Kind() {
				case reflect.Bool:
					if boolVal, err := strconv.ParseBool(envVal); err == nil {
						field.Set(reflect.ValueOf(&boolVal))
					} else {
						fmt.Fprintf(os.Stderr, "WARNING: ignoring invalid value %q for %s: %s\n", envVal, envKey, err)
					}
				default:
					fmt.Fprintf(os.Stderr, "WARNING: env var %s targets unsupported pointer type *%s, ignoring\n", envKey, field.Type().Elem().Kind())
				}

			case reflect.Struct:
				// Recursively process nested structs
				applyEnvironmentOverrides(field, fieldType.Type, fullPath, envPrefix)
			}
		}

	case reflect.Ptr:
		if !v.IsNil() {
			applyEnvironmentOverrides(v.Elem(), t.Elem(), pathPrefix, envPrefix)
		}
	}
}

// applyMapFromEnv populates a map[string]any field from environment variables.
// It scans for env vars with the given prefix (e.g., MAYBE_DONT_VALIDATION_AI_PARAMETERS_)
// and inserts key-value pairs with auto-detected types (float64, bool, string).
// All numeric values are stored as float64 for consistency with JSON/YAML unmarshaling
// into map[string]any, which always uses float64 for numbers.
func applyMapFromEnv(field reflect.Value, envKeyPrefix string) {
	prefix := envKeyPrefix + "_"

	for _, env := range os.Environ() {
		idx := strings.Index(env, "=")
		if idx <= 0 {
			continue
		}
		key := env[:idx]
		value := env[idx+1:]

		if !strings.HasPrefix(key, prefix) {
			continue
		}

		// Extract the map key name and convert to lowercase
		mapKey := strings.ToLower(strings.TrimPrefix(key, prefix))
		if mapKey == "" {
			continue
		}

		// Initialize map if nil
		if field.IsNil() {
			field.Set(reflect.MakeMap(field.Type()))
		}

		// Auto-detect value type: try float64, bool, then fall back to string.
		// All numbers become float64 to match JSON/YAML unmarshaling behavior.
		var parsed any
		if floatVal, err := strconv.ParseFloat(value, 64); err == nil {
			parsed = floatVal
		} else if boolVal, err := strconv.ParseBool(value); err == nil {
			parsed = boolVal
		} else {
			parsed = value
		}

		field.SetMapIndex(reflect.ValueOf(mapKey), reflect.ValueOf(parsed))
	}
}

// restoreDownstreamEnvKeyCase replaces each downstream server's Env map with
// the one in the config file, keeping variable names as written. Viper
// lowercases every map key it loads, and environment variable names are case
// sensitive (GITHUB_TOKEN, http_proxy). Server names are matched lowercased,
// the same way viper stores them.
func restoreDownstreamEnvKeyCase(cfg *Config, configFile string) error {
	data, err := os.ReadFile(configFile)
	if err != nil {
		return fmt.Errorf("failed to read %s: %w", configFile, err)
	}
	var raw struct {
		DownstreamMCPServers map[string]struct {
			Env map[string]string `yaml:"env"`
		} `yaml:"downstream_mcp_servers"`
	}
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("failed to parse %s: %w", configFile, err)
	}
	for name, server := range raw.DownstreamMCPServers {
		if server.Env == nil {
			continue
		}
		key := strings.ToLower(name)
		client, ok := cfg.DownstreamMCPServers[key]
		if !ok {
			continue
		}
		client.Env = server.Env
		cfg.DownstreamMCPServers[key] = client
	}
	return nil
}

// knownClientConfigFields contains the valid field path suffixes for ClientConfig.
// These are derived from the mapstructure tags and used to identify where the client name
// ends and the field path begins when parsing environment variables.
var knownClientConfigFields = map[string]bool{
	"TYPE":                          true,
	"URL":                           true,
	"DOWNSTREAM_URL":                true,
	"COMMAND":                       true,
	"ARGS":                          true,
	"COMMAND_ARGS":                  true,
	"ALLOW_CROSS_ORIGIN_REDIRECTS":  true,
	"EXPOSE_PROMPTS":                true,
	"EXPOSE_RESOURCES":              true,
	"STARTUP_TIMEOUT_MS":            true,
	"INITIALIZATION_RETRIES":        true,
	"RETRY_DELAY_MS":                true,
	"CAPABILITY_DISCOVERY_DELAY_MS": true,
	"CAPABILITY_DISCOVERY_RETRIES":  true,
	"CAPABILITY_RETRY_DELAY_MS":     true,
	"AUTH_PASS_THROUGH_ENABLED":     true,
	"AUTH_PASS_THROUGH_HEADERS":     true, // compact format
	"SSE_HEADERS":                   true, // prefix for SSE headers
	"HTTP_HEADERS":                  true, // prefix for HTTP headers
	"ENV":                           true, // prefix for stdio environment variables
}

// parseCompactHeaders parses the compact header format: "source:target[:format][;...]"
// Returns a slice of CredentialMapping or an error if the format is invalid.
func parseCompactHeaders(value string) ([]CredentialMapping, error) {
	if value == "" {
		return nil, nil
	}

	var mappings []CredentialMapping
	headerParts := strings.Split(value, ";")

	for i, headerPart := range headerParts {
		headerPart = strings.TrimSpace(headerPart)
		if headerPart == "" {
			continue
		}

		// Check for at least one colon
		if !strings.Contains(headerPart, ":") {
			return nil, fmt.Errorf("header mapping %d must contain at least one colon (format: source_header:target_header[:format])", i)
		}

		// Split by colon, max 3 parts (source:target:format)
		parts := strings.SplitN(headerPart, ":", 3)

		mapping := CredentialMapping{
			SourceHeader: strings.TrimSpace(parts[0]),
			TargetHeader: strings.TrimSpace(parts[1]),
		}

		if len(parts) > 2 {
			mapping.Format = strings.TrimSpace(parts[2])
		}

		if mapping.SourceHeader == "" {
			return nil, fmt.Errorf("header mapping %d: source_header cannot be empty", i)
		}
		if mapping.TargetHeader == "" {
			return nil, fmt.Errorf("header mapping %d: target_header cannot be empty", i)
		}

		mappings = append(mappings, mapping)
	}

	return mappings, nil
}

// extractClientNameAndPath extracts the client name and remaining field path from an env var suffix.
// A server name followed by a map field stays ambiguous when the map key is
// itself a field name: LOCAL_ENV_TYPE is server "local-env" with field TYPE,
// not server "local" with env var TYPE. Use YAML for such keys.
// For example: "GITHUB_AUTH_PASS_THROUGH_ENABLED" -> ("github", "AUTH_PASS_THROUGH_ENABLED")
// Client names use underscores in env vars, converted to hyphens: "AWS_DOCS" -> "aws-docs"
func extractClientNameAndPath(suffix string) (clientName string, fieldPath string, ok bool) {
	parts := strings.Split(suffix, "_")
	split := func(i int) (string, string) {
		// Convert underscores to hyphens for client name, lowercase
		name := strings.ToLower(strings.ReplaceAll(strings.Join(parts[:i], "_"), "_", "-"))
		return name, strings.Join(parts[i:], "_")
	}

	// Prefer a split whose remainder is exactly a field, so DEV_ENV_COMMAND is
	// server "dev-env" with field COMMAND rather than server "dev" with a stdio
	// env var named COMMAND.
	for i := 1; i < len(parts); i++ {
		if name, path := split(i); knownClientConfigFields[path] {
			return name, path, true
		}
	}

	// Otherwise take the shortest server name whose remainder starts with a
	// map or indexed field (ENV_*, HTTP_HEADERS_*, AUTH_PASS_THROUGH_HEADERS_0_*).
	for i := 1; i <= len(parts); i++ {
		if name, path := split(i); isValidFieldPath(path) {
			return name, path, true
		}
	}

	return "", "", false
}

// isValidFieldPath checks if a path starts with a known ClientConfig field.
func isValidFieldPath(path string) bool {
	if path == "" {
		return false
	}

	// Direct match
	if knownClientConfigFields[path] {
		return true
	}

	// Check for prefix match (e.g., "AUTH_PASS_THROUGH_HEADERS_0_SOURCE_HEADER" starts with known field)
	for field := range knownClientConfigFields {
		if strings.HasPrefix(path, field+"_") {
			return true
		}
	}

	return false
}

// parseDownstreamServersFromEnv scans environment variables and builds/updates
// the DownstreamMCPServers map from MAYBE_DONT_DOWNSTREAM_MCP_SERVERS_* vars.
// It returns an error naming each variable whose value can't be applied.
func parseDownstreamServersFromEnv(servers map[string]ClientConfig, envPrefix string) (map[string]ClientConfig, error) {
	if servers == nil {
		servers = make(map[string]ClientConfig)
	}

	prefix := envPrefix + "_DOWNSTREAM_MCP_SERVERS_"

	// Collect all relevant env vars
	envVars := make(map[string]string)
	for _, env := range os.Environ() {
		if idx := strings.Index(env, "="); idx > 0 {
			key := env[:idx]
			value := env[idx+1:]
			if strings.HasPrefix(key, prefix) {
				envVars[key] = value
			}
		}
	}

	// Group by client name, keeping each variable's name for error messages
	type envField struct{ envKey, value string }
	clientEnvVars := make(map[string]map[string]envField)
	for envKey, envValue := range envVars {
		suffix := strings.TrimPrefix(envKey, prefix)
		clientName, fieldPath, ok := extractClientNameAndPath(suffix)
		if !ok {
			continue // Skip unrecognized patterns
		}

		if clientEnvVars[clientName] == nil {
			clientEnvVars[clientName] = make(map[string]envField)
		}
		clientEnvVars[clientName][fieldPath] = envField{envKey: envKey, value: envValue}
	}

	// Process each client
	var errs []error
	for clientName, fields := range clientEnvVars {
		client := servers[clientName] // Get existing or zero value

		// Process each field
		for fieldPath, field := range fields {
			if err := applyClientConfigField(&client, fieldPath, field.value); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", field.envKey, err))
			}
		}

		servers[clientName] = client
	}

	return servers, errors.Join(errs...)
}

// applyClientConfigField applies a single field value to a ClientConfig based on the field path.
// The expose fields reject a value that isn't a boolean, because ignoring it would leave
// prompts or resources exposed that the operator meant to hide. Other fields keep their
// historical behavior of ignoring unparseable values.
func applyClientConfigField(client *ClientConfig, fieldPath, value string) error {
	switch {
	case fieldPath == "TYPE":
		client.Type = value
	case fieldPath == "URL":
		client.URL = value
	case fieldPath == "DOWNSTREAM_URL":
		client.DownstreamURL = value
	case fieldPath == "COMMAND":
		client.Command = value
	case fieldPath == "ARGS":
		client.Args = splitCommaSeparated(value)
	case fieldPath == "COMMAND_ARGS":
		client.CommandArgs = splitCommaSeparated(value)
	case fieldPath == "ALLOW_CROSS_ORIGIN_REDIRECTS":
		if v, err := strconv.ParseBool(value); err == nil {
			client.AllowCrossOriginRedirects = v
		}
	case fieldPath == "EXPOSE_PROMPTS":
		v, err := strconv.ParseBool(value)
		if err != nil {
			return fmt.Errorf("invalid boolean %q", value)
		}
		client.ExposePrompts = &v
	case fieldPath == "EXPOSE_RESOURCES":
		v, err := strconv.ParseBool(value)
		if err != nil {
			return fmt.Errorf("invalid boolean %q", value)
		}
		client.ExposeResources = &v
	case fieldPath == "STARTUP_TIMEOUT_MS":
		if v, err := strconv.Atoi(value); err == nil {
			client.StartupTimeoutMs = v
		}
	case fieldPath == "INITIALIZATION_RETRIES":
		if v, err := strconv.Atoi(value); err == nil {
			client.InitializationRetries = v
		}
	case fieldPath == "RETRY_DELAY_MS":
		if v, err := strconv.Atoi(value); err == nil {
			client.RetryDelayMs = v
		}
	case fieldPath == "CAPABILITY_DISCOVERY_DELAY_MS":
		if v, err := strconv.Atoi(value); err == nil {
			client.CapabilityDiscoveryDelayMs = v
		}
	case fieldPath == "CAPABILITY_DISCOVERY_RETRIES":
		if v, err := strconv.Atoi(value); err == nil {
			client.CapabilityDiscoveryRetries = v
		}
	case fieldPath == "CAPABILITY_RETRY_DELAY_MS":
		if v, err := strconv.Atoi(value); err == nil {
			client.CapabilityRetryDelayMs = v
		}
	case fieldPath == "AUTH_PASS_THROUGH_ENABLED":
		if v, err := strconv.ParseBool(value); err == nil {
			client.Auth.PassThrough.Enabled = v
		}
	case fieldPath == "AUTH_PASS_THROUGH_HEADERS":
		// Compact format
		if headers, err := parseCompactHeaders(value); err == nil {
			client.Auth.PassThrough.Headers = headers
		}
	case strings.HasPrefix(fieldPath, "AUTH_PASS_THROUGH_HEADERS_"):
		// Indexed format: AUTH_PASS_THROUGH_HEADERS_0_SOURCE_HEADER
		applyIndexedHeader(client, fieldPath, value)
	case strings.HasPrefix(fieldPath, "HTTP_HEADERS_"):
		headerName := strings.TrimPrefix(fieldPath, "HTTP_HEADERS_")
		if client.HTTPConfig.Headers == nil {
			client.HTTPConfig.Headers = make(map[string]string)
		}
		client.HTTPConfig.Headers[headerName] = value
	case strings.HasPrefix(fieldPath, "ENV_"):
		// The variable name keeps its case: ..._ENV_GITHUB_TOKEN sets GITHUB_TOKEN
		envName := strings.TrimPrefix(fieldPath, "ENV_")
		if client.Env == nil {
			client.Env = make(map[string]string)
		}
		client.Env[envName] = value
	case strings.HasPrefix(fieldPath, "SSE_HEADERS_"):
		headerName := strings.TrimPrefix(fieldPath, "SSE_HEADERS_")
		if client.SSEConfig.Headers == nil {
			client.SSEConfig.Headers = make(map[string]string)
		}
		client.SSEConfig.Headers[headerName] = value
	}
	return nil
}

// applyIndexedHeader handles indexed header format: AUTH_PASS_THROUGH_HEADERS_0_SOURCE_HEADER
func applyIndexedHeader(client *ClientConfig, fieldPath, value string) {
	// Remove the prefix to get "0_SOURCE_HEADER"
	remainder := strings.TrimPrefix(fieldPath, "AUTH_PASS_THROUGH_HEADERS_")
	parts := strings.SplitN(remainder, "_", 2)
	if len(parts) != 2 {
		return
	}

	index, err := strconv.Atoi(parts[0])
	if err != nil || index < 0 {
		return
	}

	fieldName := parts[1]

	// Ensure the slice is large enough
	for len(client.Auth.PassThrough.Headers) <= index {
		client.Auth.PassThrough.Headers = append(client.Auth.PassThrough.Headers, CredentialMapping{})
	}

	switch fieldName {
	case "SOURCE_HEADER":
		client.Auth.PassThrough.Headers[index].SourceHeader = value
	case "TARGET_HEADER":
		client.Auth.PassThrough.Headers[index].TargetHeader = value
	case "FORMAT":
		client.Auth.PassThrough.Headers[index].Format = value
	}
}

// splitCommaSeparated splits a comma-separated string into a slice, trimming whitespace.
func splitCommaSeparated(value string) []string {
	if value == "" {
		return nil
	}
	parts := strings.Split(value, ",")
	result := make([]string, 0, len(parts))
	for _, part := range parts {
		trimmed := strings.TrimSpace(part)
		if trimmed != "" {
			result = append(result, trimmed)
		}
	}
	return result
}

// ConfigPathToEnvVar converts a YAML config path to its environment variable equivalent.
// e.g., "downstream_mcp_servers[github].url" -> "MAYBE_DONT_DOWNSTREAM_MCP_SERVERS_GITHUB_URL"
func ConfigPathToEnvVar(path string) string {
	// Remove brackets and replace with underscores
	result := strings.ReplaceAll(path, "[", "_")
	result = strings.ReplaceAll(result, "]", "")
	result = strings.ReplaceAll(result, ".", "_")
	result = strings.ReplaceAll(result, "-", "_")
	return "MAYBE_DONT_" + strings.ToUpper(result)
}

// expandEnvironmentVariables recursively expands environment variables in string fields
// of a struct using os.ExpandEnv. This processes ${VAR} and $VAR syntax.
func expandEnvironmentVariables(v reflect.Value) {
	if !v.IsValid() || !v.CanSet() {
		return
	}

	switch v.Kind() {
	case reflect.String:
		// Expand environment variables in string fields
		expanded := os.ExpandEnv(v.String())
		v.SetString(expanded)

	case reflect.Struct:
		// Recursively process struct fields
		for i := 0; i < v.NumField(); i++ {
			field := v.Field(i)
			if field.CanSet() {
				expandEnvironmentVariables(field)
			}
		}

	case reflect.Slice:
		// Process slice elements
		for i := 0; i < v.Len(); i++ {
			expandEnvironmentVariables(v.Index(i))
		}

	case reflect.Map:
		// Process map values
		if v.Type().Elem().Kind() == reflect.String {
			// Handle string maps (like headers)
			for _, key := range v.MapKeys() {
				val := v.MapIndex(key)
				if val.IsValid() && val.Kind() == reflect.String {
					expanded := os.ExpandEnv(val.String())
					v.SetMapIndex(key, reflect.ValueOf(expanded))
				}
			}
		} else {
			// Handle maps with non-string values (like map[string]ClientConfig)
			for _, key := range v.MapKeys() {
				val := v.MapIndex(key)
				if val.IsValid() {
					// For struct values in maps, we need to create a new value
					// since map elements are not addressable
					elemCopy := reflect.New(val.Type()).Elem()
					elemCopy.Set(val)
					expandEnvironmentVariables(elemCopy)
					v.SetMapIndex(key, elemCopy)
				}
			}
		}

	case reflect.Ptr:
		// Dereference pointer and process
		if !v.IsNil() {
			expandEnvironmentVariables(v.Elem())
		}

	case reflect.Interface:
		// Process interface values
		if !v.IsNil() {
			expandEnvironmentVariables(v.Elem())
		}
	}
}

// ensureDir creates path if it doesn't exist and returns an error naming the path
// when it can't be used as a directory. Only a missing directory is created: a
// permission or not-a-directory error from stat is returned as is so the caller can
// report it instead of silently moving on to another location.
// Uses 0700 permissions for security (config/state may contain sensitive data).
func ensureDir(path string) error {
	info, err := os.Stat(path)
	switch {
	case err == nil && info.IsDir():
		return nil
	case err == nil:
		return fmt.Errorf("%s is not a directory", path)
	case !errors.Is(err, fs.ErrNotExist):
		return err
	}
	// MkdirAll's error names the component that failed, which may be an ancestor.
	if err := os.MkdirAll(path, 0o700); err != nil {
		return fmt.Errorf("cannot create %s: %w", path, err)
	}
	return nil
}

// ensureFileWritable verifies that a file can be created/written to.
// Creates the parent directory if needed and attempts to open the file for appending.
// This is used to fail fast at startup rather than on first write.
func ensureFileWritable(path string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("cannot create directory %s: %w", dir, err)
	}

	// Try to open the file for appending (creates if doesn't exist)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	return f.Close()
}

// ResolveConfigDir resolves the configuration directory with XDG support.
// Priority: CLI/env > XDG_CONFIG_HOME > $HOME/.config/maybe-dont
// Returns an error naming the path and cause when the resolved directory can't be used.
func ResolveConfigDir(configDir string) (string, error) {
	// Priority 1-2: CLI flag or env var takes precedence
	if configDir != "" {
		return configDir, nil
	}

	homeDir, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("cannot determine home directory: %w", err)
	}

	// Priority 3: XDG_CONFIG_HOME/maybe-dont, else priority 4: $HOME/.config/maybe-dont.
	// There is no fallback between them: XDG_CONFIG_HOME is authoritative when set, and
	// falling back from an unusable one would start the gateway with fresh defaults in
	// $HOME/.config and silently ignore the user's config file.
	configPath := filepath.Join(homeDir, ".config", "maybe-dont")
	if xdgConfig := os.Getenv("XDG_CONFIG_HOME"); xdgConfig != "" {
		configPath = filepath.Join(xdgConfig, "maybe-dont")
	}
	if err := ensureDir(configPath); err != nil {
		return "", fmt.Errorf("cannot use config directory (set --config-dir or MAYBE_DONT_CONFIG_DIR to use another): %w", err)
	}
	return configPath, nil
}

// ResolveLogDir resolves the log directory with XDG support.
// Priority: CLI/env > XDG_STATE_HOME > $HOME/.local/state/maybe-dont
// Returns the resolved path and an error if no valid log directory could be determined.
func ResolveLogDir(logDir string) (string, error) {
	// Priority 1-2: CLI flag or env var takes precedence
	if logDir != "" {
		return logDir, nil
	}

	homeDir, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("cannot determine home directory: %w", err)
	}

	// Priority 3: XDG_STATE_HOME/maybe-dont
	if xdgState := os.Getenv("XDG_STATE_HOME"); xdgState != "" {
		xdgPath := filepath.Join(xdgState, "maybe-dont")
		_ = os.MkdirAll(xdgPath, 0o700) // Best effort, 0700 for security
		return xdgPath, nil
	}

	// Priority 4: XDG default ($HOME/.local/state/maybe-dont)
	xdgDefault := filepath.Join(homeDir, ".local", "state", "maybe-dont")
	_ = os.MkdirAll(xdgDefault, 0o700) // Best effort, 0700 for security
	return xdgDefault, nil
}

// LoadConfig loads the configuration from all sources.
// configDir: directory containing config files (resolved via ResolveConfigDir if empty)
// configFileName: name of config file (defaults to "maybe-dont.yaml", falls back to deprecated names)
//
// Configuration can be provided via:
// 1. A YAML config file (maybe-dont.yaml)
// 2. Environment variables with MAYBE_DONT_ prefix (e.g., MAYBE_DONT_SERVER_TYPE)
// 3. A combination of both (environment variables override config file values)
//
// A config file is NOT required if all necessary values are provided via environment variables.
func LoadConfig(configDir, configFileName string) (*Config, error) {
	// Use the global viper instance to ensure flag bindings work
	v := viper.GetViper()

	// Set environment variable prefix
	v.SetEnvPrefix("MAYBE_DONT")
	v.AutomaticEnv()

	// Set up environment variable key mappings for nested map structures
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))

	// Resolve config directory
	resolvedConfigDir, err := ResolveConfigDir(configDir)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve config directory: %w", err)
	}

	// Set config type
	v.SetConfigType("yaml")

	// Add config path
	v.AddConfigPath(resolvedConfigDir)

	// Set defaults before reading config
	// Please note that if you add additional defaults, be sure to add the use case to TestViperConfigPathsMatchStruct.
	v.SetDefault("native_tools.audit_log.enabled", true)
	v.SetDefault("native_tools.audit_report.enabled", true)
	v.SetDefault("native_tools.list_servers.enabled", true)
	v.SetDefault("native_tools.list_sessions.enabled", true)
	v.SetDefault("native_tools.audit_log.max_entries", 100)
	v.SetDefault("native_tools.audit_report.max_entries", 1_000)
	v.SetDefault("native_tools.audit_report.timeout_seconds", 180)
	v.SetDefault("logger.path", "stderr")
	v.SetDefault("logger.level", "info")
	v.SetDefault("logger.rotation.max_size_mb", 100)
	v.SetDefault("logger.rotation.max_backups", 5)
	v.SetDefault("logger.rotation.max_age_days", 180)
	v.SetDefault("logger.rotation.compress", true)
	v.SetDefault("audit.path", "maybedont-audit.log")
	v.SetDefault("audit.filter", "all")
	v.SetDefault("audit.rotation.max_size_mb", 100)
	v.SetDefault("audit.rotation.max_backups", 5)
	v.SetDefault("audit.rotation.max_age_days", 180)
	v.SetDefault("audit.rotation.compress", true)
	v.SetDefault("validation.max_blocking_ms", 90_000)
	v.SetDefault("validation.max_rule_evaluation_ms", 45_000)
	v.SetDefault("server.session_timeout_minutes", 30)
	// Validation phase defaults
	v.SetDefault("request_validation.cel.enabled", true)
	v.SetDefault("request_validation.cel.mode", "audit_only")
	v.SetDefault("request_validation.ai.enabled", true)
	v.SetDefault("request_validation.ai.mode", "audit_only")
	v.SetDefault("response_validation.cel.enabled", false)
	v.SetDefault("response_validation.cel.mode", "audit_only")
	v.SetDefault("response_validation.ai.enabled", false)
	v.SetDefault("response_validation.ai.mode", "audit_only")
	// Intercept endpoint defaults
	v.SetDefault("intercept.enabled", true)
	v.SetDefault("intercept.shell_tool_names", []string{
		"Bash", "execute_command", "shell", "run_terminal_command", "run_command",
	})

	// Look for the config file. Default to maybe-dont.yaml unless the user named one.
	// Strip .yaml/.yml extension if present for viper.
	configName := "maybe-dont"
	if configFileName != "" {
		configName = strings.TrimSuffix(strings.TrimSuffix(configFileName, ".yaml"), ".yml")
	}
	v.SetConfigName(configName)

	// Viper's file search discards stat errors, so a config dir (or a parent) that
	// can't be searched looks the same as a missing file. Stat the file ourselves so
	// a permission problem fails startup instead of silently skipping the file.
	configFilePath := filepath.Join(resolvedConfigDir, configName+".yaml")
	if _, err := os.Stat(configFilePath); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("cannot access config file: %w", err)
	}

	// A missing config file is fine because the gateway can be configured entirely
	// via environment variables. Any other error means the file exists but could not
	// be read or parsed, and silently falling back to defaults would hide the problem.
	configFileFound := false
	var notFoundErr viper.ConfigFileNotFoundError
	if err := v.ReadInConfig(); err == nil {
		configFileFound = true
	} else if !errors.As(err, &notFoundErr) {
		return nil, fmt.Errorf("failed to read config file %s: %w", v.ConfigFileUsed(), err)
	}

	// Get the directory for resolving relative rules file paths
	// If a config file was found, use its directory; otherwise use the resolved config directory
	var configFileDir string
	if configFileFound {
		configFileDir = filepath.Dir(v.ConfigFileUsed())
	} else {
		configFileDir = resolvedConfigDir
	}

	// Unmarshal config (viper will use defaults and env vars even without a config file)
	var config Config
	if err := v.Unmarshal(&config); err != nil {
		if configFileFound {
			return nil, fmt.Errorf("error unmarshaling config from %s: %w", v.ConfigFileUsed(), err)
		}
		return nil, fmt.Errorf("error unmarshaling config: %w", err)
	}

	// Viper lowercases map keys, which is harmless for header names but would
	// rename environment variables, so restore their case from the file.
	if configFileFound {
		if err := restoreDownstreamEnvKeyCase(&config, v.ConfigFileUsed()); err != nil {
			return nil, err
		}
	}

	// Expand environment variables in all string fields (handles ${VAR} syntax in config values)
	expandEnvironmentVariables(reflect.ValueOf(&config).Elem())

	// Apply environment variable overrides using viper's configured prefix
	// This allows any config field to be set via environment variable, e.g.:
	// MAYBE_DONT_VALIDATION_AI_API_KEY, MAYBE_DONT_SERVER_LISTEN_ADDR, etc.
	applyEnvironmentOverrides(reflect.ValueOf(&config).Elem(), reflect.TypeOf(config), "", v.GetEnvPrefix())

	// Parse downstream MCP servers from environment variables
	// This allows configuring the map-based downstream_mcp_servers entirely via env vars
	config.DownstreamMCPServers, err = parseDownstreamServersFromEnv(config.DownstreamMCPServers, v.GetEnvPrefix())
	if err != nil {
		return nil, fmt.Errorf("invalid downstream server environment variable: %w", err)
	}

	// Set default server type to http if not configured
	if config.Server.Type == "" {
		config.Server.Type = ServerTypeHTTP
	}

	// Set default listen address for non-stdio servers if not set
	if config.Server.Type != ServerTypeSTDIO && config.Server.ListenAddr == "" {
		config.Server.ListenAddr = "127.0.0.1:8080"
	}

	// Set default values for native tools configuration
	if config.NativeTools.AuditReport.SystemPrompt == "" {
		config.NativeTools.AuditReport.SystemPrompt = `You are an AI security analyst reviewing MCP gateway audit logs.
Analyze the tool calls, validation results, and patterns to provide insights on:
- Security concerns or policy violations
- Usage patterns and anomalies
- Recommendations for policy improvements

When reporting concerns, prioritize them by potential business impact:
1. HIGH: Direct monetary loss, data breach, regulatory violations, service outages
2. MEDIUM: Reputational damage, customer trust erosion, operational inefficiencies
3. LOW: Minor policy deviations, informational findings, optimization opportunities

For each concern, estimate the potential impact category and explain the reasoning.`
	}

	// Collect errors from loading policy rules files
	// These are collected here so they can be reported alongside validation errors
	var loadErrors []string

	// Load CEL request policies from rules file (if enabled)
	if config.RequestValidation.CEL.Enabled {
		if config.RequestValidation.CEL.RulesFile == "" {
			loadErrors = append(loadErrors, "request_validation.cel is enabled but rules_file is not specified")
		} else if err := ValidateRelativePath(config.RequestValidation.CEL.RulesFile); err != nil {
			loadErrors = append(loadErrors, fmt.Sprintf("request_validation.cel.rules_file: %s", err.Error()))
		} else {
			resolvedPath := resolveRulesFilePath(config.RequestValidation.CEL.RulesFile, configFileDir)
			policies, err := LoadPoliciesFromFile(resolvedPath)
			if err != nil {
				loadErrors = append(loadErrors, fmt.Sprintf("error loading CEL request policies from file: %v", err))
			} else {
				config.RequestValidation.CEL.Rules = policies
			}
		}
	}

	// Load AI request policies from rules file (if enabled)
	if config.RequestValidation.AI.Enabled {
		if config.RequestValidation.AI.RulesFile == "" {
			loadErrors = append(loadErrors, "request_validation.ai is enabled but rules_file is not specified")
		} else if err := ValidateRelativePath(config.RequestValidation.AI.RulesFile); err != nil {
			loadErrors = append(loadErrors, fmt.Sprintf("request_validation.ai.rules_file: %s", err.Error()))
		} else {
			resolvedPath := resolveRulesFilePath(config.RequestValidation.AI.RulesFile, configFileDir)
			aiPolicies, err := LoadAIPoliciesFromFile(resolvedPath)
			if err != nil {
				loadErrors = append(loadErrors, fmt.Sprintf("error loading AI request policies from file: %v", err))
			} else {
				config.RequestValidation.AI.Rules = aiPolicies
			}
		}
	}

	// Load CEL response policies from rules file (if enabled)
	if config.ResponseValidation.CEL.Enabled {
		if config.ResponseValidation.CEL.RulesFile == "" {
			loadErrors = append(loadErrors, "response_validation.cel is enabled but rules_file is not specified")
		} else if err := ValidateRelativePath(config.ResponseValidation.CEL.RulesFile); err != nil {
			loadErrors = append(loadErrors, fmt.Sprintf("response_validation.cel.rules_file: %s", err.Error()))
		} else {
			resolvedPath := resolveRulesFilePath(config.ResponseValidation.CEL.RulesFile, configFileDir)
			responsePolicies, err := LoadResponsePoliciesFromFile(resolvedPath)
			if err != nil {
				loadErrors = append(loadErrors, fmt.Sprintf("error loading CEL response policies from file: %v", err))
			} else {
				config.ResponseValidation.CEL.Rules = responsePolicies
			}
		}
	}

	// Load AI response policies from rules file (if enabled)
	if config.ResponseValidation.AI.Enabled {
		if config.ResponseValidation.AI.RulesFile == "" {
			loadErrors = append(loadErrors, "response_validation.ai is enabled but rules_file is not specified")
		} else if err := ValidateRelativePath(config.ResponseValidation.AI.RulesFile); err != nil {
			loadErrors = append(loadErrors, fmt.Sprintf("response_validation.ai.rules_file: %s", err.Error()))
		} else {
			resolvedPath := resolveRulesFilePath(config.ResponseValidation.AI.RulesFile, configFileDir)
			aiResponsePolicies, err := LoadAIResponsePoliciesFromFile(resolvedPath)
			if err != nil {
				loadErrors = append(loadErrors, fmt.Sprintf("error loading AI response policies from file: %v", err))
			} else {
				config.ResponseValidation.AI.Rules = aiResponsePolicies
			}
		}
	}

	// Normalize client configs - handle field aliases
	for name, client := range config.DownstreamMCPServers {
		// Handle URL alias
		if client.URL != "" && client.DownstreamURL == "" {
			client.DownstreamURL = client.URL
		}
		// Handle Args alias
		if len(client.Args) > 0 && len(client.CommandArgs) == 0 {
			client.CommandArgs = client.Args
		}
		config.DownstreamMCPServers[name] = client
	}

	// Set default values for client initialization configuration
	for name, client := range config.DownstreamMCPServers {
		if client.StartupTimeoutMs == 0 {
			client.StartupTimeoutMs = 30000 // 30 seconds
		}
		if client.InitializationRetries == 0 {
			client.InitializationRetries = 5
		}
		if client.RetryDelayMs == 0 {
			client.RetryDelayMs = 100 // 100ms base delay
		}

		// Set default values for capability discovery
		if client.CapabilityDiscoveryDelayMs == 0 {
			if client.Type == "stdio" {
				client.CapabilityDiscoveryDelayMs = 1000 // 1 second for stdio clients
			} else {
				client.CapabilityDiscoveryDelayMs = 0 // No delay for http/sse clients
			}
		}
		if client.CapabilityDiscoveryRetries == 0 {
			client.CapabilityDiscoveryRetries = 3
		}
		if client.CapabilityRetryDelayMs == 0 {
			client.CapabilityRetryDelayMs = 500 // 500ms delay between capability retries
		}

		// Prompts and resources are exposed unless turned off. They are
		// audited but not policy-checked; see ClientConfig.ExposePrompts.
		if client.ExposePrompts == nil {
			client.ExposePrompts = boolPtr(true)
		}
		if client.ExposeResources == nil {
			client.ExposeResources = boolPtr(true)
		}
		config.DownstreamMCPServers[name] = client
	}

	if removedSSETLSConfigured(v) {
		loadErrors = append(loadErrors, removedSSETLSMessage)
	}

	// Normalize policy modes before validation (converts empty string → enforce)
	normalizePolicyModes(&config)

	// Validate config with context about whether a config file was found
	if err := validateConfigWithOptions(&config, configFileFound, loadErrors); err != nil {
		return nil, err
	}

	return &config, nil
}

const removedSSETLSMessage = "server.sse.tls is not supported and has been removed; " +
	"terminate TLS in a reverse proxy in front of the gateway, then remove server.sse.tls from your config"

// removedSSETLSConfigured reports whether the removed server.sse.tls setting is
// present in the config file or the environment. It never enabled TLS, so startup
// fails rather than ignoring it and letting someone believe the gateway serves HTTPS.
// The env vars are scanned directly because the setting no longer exists in the
// Config struct, so neither viper nor applyEnvironmentOverrides would see them.
func removedSSETLSConfigured(v *viper.Viper) bool {
	const key = "server.sse.tls"
	if v.InConfig(key) {
		return true
	}
	// InConfig only walks nested maps, so a flat dotted key such as
	// "server.sse.tls.enabled: true" at the top level of the file is only
	// visible in viper's flattened key list.
	for _, k := range v.AllKeys() {
		if k == key || strings.HasPrefix(k, key+".") {
			return true
		}
	}
	// Compare case-insensitively so a lowercase name (which Windows treats as
	// the same variable) is caught too.
	envPrefix := strings.ToUpper(v.GetEnvPrefix() + "_SERVER_SSE_TLS")
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		name = strings.ToUpper(name)
		if name == envPrefix || strings.HasPrefix(name, envPrefix+"_") {
			return true
		}
	}
	return false
}

// ValidationContext provides additional context for configuration validation
type ValidationContext struct {
	ConfigFileFound bool
}

// aiKeyRequiredMessage explains a missing AI API key: which enabled settings
// need it, and that turning them off is the alternative. The default config
// enables AI request validation and the audit report tool, so this is the
// first error a new user without an API key sees.
func aiKeyRequiredMessage(provider string, aiRequestEnabled, aiResponseEnabled, auditReportEnabled bool) string {
	var needKey []string
	if aiRequestEnabled {
		needKey = append(needKey, "request_validation.ai.enabled")
	}
	if aiResponseEnabled {
		needKey = append(needKey, "response_validation.ai.enabled")
	}
	if auditReportEnabled {
		needKey = append(needKey, "native_tools.audit_report.enabled")
	}
	// Only the default OpenAI setup reads OPENAI_API_KEY; pointing an
	// Anthropic or OpenAI-compatible user at it would send them the wrong way.
	setKey := "Set it"
	if provider == "" || provider == "openai" {
		setKey = "Set it (the default config reads ${OPENAI_API_KEY})"
	}
	return fmt.Sprintf("required when AI validation or audit report is enabled. %s, or to run without AI set %s to false",
		setKey, strings.Join(needKey, ", "))
}

// ValidateConfig validates the configuration and collects all errors.
// This is a convenience wrapper around ValidateConfigWithContext that assumes
// a config file was found (for backwards compatibility with tests).
func ValidateConfig(cfg *Config) error {
	return ValidateConfigWithContext(cfg, true)
}

// ValidateConfigWithContext validates the configuration and collects all errors.
// The configFileFound parameter indicates whether a config file was successfully loaded.
// If false and validation fails, additional guidance is provided about using environment variables.
func ValidateConfigWithContext(cfg *Config, configFileFound bool) error {
	return validateConfigWithOptions(cfg, configFileFound, nil)
}

// httpURLError returns why rawURL can't be used as a downstream or AI
// provider URL, or "" if it can. Both are reached with net/http, so the URL
// must be an absolute http or https URL with a host. Anything else fails at
// connect time with an error that quotes the URL, credentials included. The
// message never includes rawURL, which can hold a token; the scheme is safe
// to show.
func httpURLError(rawURL string) string {
	const want = "must be an http or https URL with a host"
	u, err := url.Parse(rawURL)
	if err != nil {
		return want + " (it could not be parsed)"
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		if u.Opaque != "" || u.Scheme == "" {
			// A scheme-less "user:token@host" parses with the user as the
			// scheme, so the scheme is only shown when it is followed by //.
			return want + " (it has no scheme)"
		}
		return fmt.Sprintf("%s (got scheme %q)", want, u.Scheme)
	}
	if u.Host == "" {
		return want + " (it has no host)"
	}
	return ""
}

// configError creates an error message with optional env var hint.
// path is the YAML config path (e.g., "downstream_mcp_servers[github].url")
// message is the error description
func configError(path, message string) string {
	envVar := ConfigPathToEnvVar(path)
	return fmt.Sprintf("%s: %s\n     (env var: %s)", path, message, envVar)
}

// configErrorSimple creates an error message without a specific path.
func configErrorSimple(message string) string {
	return message
}

// validateConfigWithOptions is the internal implementation that validates the configuration,
// collects all errors (including any pre-existing load errors), and provides contextual guidance.
func validateConfigWithOptions(cfg *Config, configFileFound bool, loadErrors []string) error {
	// Start with any errors from loading policy files
	var errors []string
	errors = append(errors, loadErrors...)

	// Validate policy modes (must be "audit_only" or "enforce" after normalization)
	modeChecks := []struct {
		path string
		mode PolicyMode
	}{
		{"request_validation.cel.mode", cfg.RequestValidation.CEL.Mode},
		{"request_validation.ai.mode", cfg.RequestValidation.AI.Mode},
		{"response_validation.cel.mode", cfg.ResponseValidation.CEL.Mode},
		{"response_validation.ai.mode", cfg.ResponseValidation.AI.Mode},
	}
	for _, mc := range modeChecks {
		if !mc.mode.IsValid() {
			errors = append(errors, configError(mc.path, invalidPolicyModeMessage(mc.mode)))
		}
	}

	// Validate per-rule policy modes
	for i, rule := range cfg.RequestValidation.CEL.Rules {
		if !rule.Mode.IsValid() {
			errors = append(errors, fmt.Sprintf("request_validation.cel.rules[%d] (%s): %s", i, rule.Name, invalidPolicyModeMessage(rule.Mode)))
		}
	}
	for i, rule := range cfg.RequestValidation.AI.Rules {
		if !rule.Mode.IsValid() {
			errors = append(errors, fmt.Sprintf("request_validation.ai.rules[%d] (%s): %s", i, rule.Name, invalidPolicyModeMessage(rule.Mode)))
		}
	}
	for i, rule := range cfg.ResponseValidation.CEL.Rules {
		if !rule.Mode.IsValid() {
			errors = append(errors, fmt.Sprintf("response_validation.cel.rules[%d] (%s): %s", i, rule.Name, invalidPolicyModeMessage(rule.Mode)))
		}
	}
	for i, rule := range cfg.ResponseValidation.AI.Rules {
		if !rule.Mode.IsValid() {
			errors = append(errors, fmt.Sprintf("response_validation.ai.rules[%d] (%s): %s", i, rule.Name, invalidPolicyModeMessage(rule.Mode)))
		}
	}

	// Validate server type
	switch cfg.Server.Type {
	case ServerTypeSTDIO, ServerTypeHTTP, ServerTypeSSE:
		// Valid server type
	default:
		errors = append(errors, fmt.Sprintf("invalid server type: %s", cfg.Server.Type))
	}

	// Validate server configuration
	if cfg.Server.Type != ServerTypeSTDIO && cfg.Server.ListenAddr == "" {
		errors = append(errors, configError("server.listen_addr", fmt.Sprintf("required for %s server type", cfg.Server.Type)))
	}

	// Validate each client in the map
	for name, client := range cfg.DownstreamMCPServers {
		// env only reaches a process the gateway spawns; on an http or sse
		// server it would be silently ignored
		if len(client.Env) > 0 && client.Type != "stdio" {
			errors = append(errors, configError(fmt.Sprintf("downstream_mcp_servers[%s].env", name),
				fmt.Sprintf("only supported for stdio servers, not %s", client.Type)))
		}
		// ${VAR} on an unset variable expands to "", which would start the
		// server with, say, an empty token and no hint why it fails
		for envName, value := range client.Env {
			if value == "" {
				fmt.Fprintf(os.Stderr, "WARNING: downstream_mcp_servers[%s].env.%s is empty; if it uses ${VAR}, that variable is not set\n", name, envName)
			}
		}

		// Validate client type and required fields
		switch client.Type {
		case "stdio":
			if client.Command == "" {
				errors = append(errors, configError(fmt.Sprintf("downstream_mcp_servers[%s].command", name), "required when type is stdio"))
			}
		case "sse", "http":
			urlPath := fmt.Sprintf("downstream_mcp_servers[%s].url", name)
			if client.DownstreamURL == "" {
				errors = append(errors, configError(urlPath, fmt.Sprintf("required when type is %s", client.Type)))
			} else if msg := httpURLError(client.DownstreamURL); msg != "" {
				errors = append(errors, configError(urlPath, msg))
			}
		default:
			errors = append(errors, configError(fmt.Sprintf("downstream_mcp_servers[%s].type", name), fmt.Sprintf("invalid value: %s", client.Type)))
		}

		// Validate timeout/retry values
		if client.StartupTimeoutMs < 0 {
			errors = append(errors, fmt.Sprintf("downstream_mcp_servers[%s].startup_timeout_ms must be non-negative", name))
		}
		if client.StartupTimeoutMs > 300000 { // 5 minutes max
			errors = append(errors, fmt.Sprintf("downstream_mcp_servers[%s].startup_timeout_ms must be less than 300000ms (5 minutes)", name))
		}
		if client.InitializationRetries < 0 {
			errors = append(errors, fmt.Sprintf("downstream_mcp_servers[%s].initialization_retries must be non-negative", name))
		}
		if client.InitializationRetries > 10 {
			errors = append(errors, fmt.Sprintf("downstream_mcp_servers[%s].initialization_retries must be less than 10", name))
		}
		if client.RetryDelayMs < 0 {
			errors = append(errors, fmt.Sprintf("downstream_mcp_servers[%s].retry_delay_ms must be non-negative", name))
		}
		if client.RetryDelayMs > 10000 { // 10 seconds max
			errors = append(errors, fmt.Sprintf("downstream_mcp_servers[%s].retry_delay_ms must be less than 10000ms (10 seconds)", name))
		}
		if client.CapabilityDiscoveryDelayMs < 0 {
			errors = append(errors, fmt.Sprintf("downstream_mcp_servers[%s].capability_discovery_delay_ms must be non-negative", name))
		}
		if client.CapabilityDiscoveryDelayMs > 60000 { // 1 minute max
			errors = append(errors, fmt.Sprintf("downstream_mcp_servers[%s].capability_discovery_delay_ms must be less than 60000ms (1 minute)", name))
		}
		if client.CapabilityDiscoveryRetries < 0 {
			errors = append(errors, fmt.Sprintf("downstream_mcp_servers[%s].capability_discovery_retries must be non-negative", name))
		}
		if client.CapabilityDiscoveryRetries > 10 {
			errors = append(errors, fmt.Sprintf("downstream_mcp_servers[%s].capability_discovery_retries must be less than 10", name))
		}
		if client.CapabilityRetryDelayMs < 0 {
			errors = append(errors, fmt.Sprintf("downstream_mcp_servers[%s].capability_retry_delay_ms must be non-negative", name))
		}
		if client.CapabilityRetryDelayMs > 30000 { // 30 seconds max
			errors = append(errors, fmt.Sprintf("downstream_mcp_servers[%s].capability_retry_delay_ms must be less than 30000ms (30 seconds)", name))
		}

		// Validate pass-through auth configuration
		if client.Auth.PassThrough.Enabled {
			// Only HTTP/SSE transports support pass-through auth
			if client.Type == "http" || client.Type == "sse" {
				// HTTP/SSE requires header mappings
				if len(client.Auth.PassThrough.Headers) == 0 {
					errors = append(errors,
						configError(fmt.Sprintf("downstream_mcp_servers[%s].auth.pass_through.headers", name),
							fmt.Sprintf("required when pass_through is enabled for %s transport", client.Type)))
				}

				// Validate each header mapping
				for i, mapping := range client.Auth.PassThrough.Headers {
					if mapping.SourceHeader == "" {
						errors = append(errors,
							configError(fmt.Sprintf("downstream_mcp_servers[%s].auth.pass_through.headers[%d].source_header", name, i),
								"required"))
					}
					if mapping.TargetHeader == "" {
						errors = append(errors,
							configError(fmt.Sprintf("downstream_mcp_servers[%s].auth.pass_through.headers[%d].target_header", name, i),
								"required"))
					}
				}
			} else {
				errors = append(errors,
					configErrorSimple(fmt.Sprintf("downstream_mcp_servers[%s]: pass_through auth is only supported for http and sse transports, not %s",
						name, client.Type)))
			}
		}
	}

	// Validate AI configuration when any AI feature is enabled
	// AI credentials are required when AI request validation, AI response validation, or audit report is enabled
	aiRequestEnabled := cfg.RequestValidation.AI.Enabled
	aiResponseEnabled := cfg.ResponseValidation.AI.Enabled
	auditReportEnabled := cfg.NativeTools.AuditReport.Enabled

	if aiRequestEnabled || aiResponseEnabled || auditReportEnabled {
		// Validate provider (empty string defaults to "openai" at runtime)
		validProviders := map[string]bool{"": true, "openai": true, "openai_compatible": true, "anthropic": true}
		if !validProviders[cfg.Validation.AI.Provider] {
			errors = append(errors, configError("validation.ai.provider",
				fmt.Sprintf("must be one of: openai, openai_compatible, anthropic (got %q)", cfg.Validation.AI.Provider)))
		}

		// Log deprecation warning if provider is not explicitly set
		if cfg.Validation.AI.Provider == "" {
			fmt.Fprintf(os.Stderr, "DEPRECATION: validation.ai.provider not set, defaulting to 'openai'. "+
				"Please explicitly set the provider field; this will be required in a future version.\n")
		}

		if cfg.Validation.AI.APIKey == "" {
			errors = append(errors, configError("validation.ai.api_key", aiKeyRequiredMessage(cfg.Validation.AI.Provider, aiRequestEnabled, aiResponseEnabled, auditReportEnabled)))
		}

		// Endpoint is required only for openai_compatible; openai and anthropic have sensible defaults
		if cfg.Validation.AI.Provider == "openai_compatible" && cfg.Validation.AI.Endpoint == "" {
			errors = append(errors, configError("validation.ai.endpoint", "required when provider is openai_compatible"))
		}

		// Validate endpoint URL format if provided
		if cfg.Validation.AI.Endpoint != "" {
			if msg := httpURLError(cfg.Validation.AI.Endpoint); msg != "" {
				errors = append(errors, configError("validation.ai.endpoint", msg))
			}
		}

		if cfg.Validation.AI.Model == "" {
			errors = append(errors, configError("validation.ai.model", "required when AI validation or audit report is enabled"))
		}
	}

	// Validate global validation timeout values
	if cfg.Validation.MaxBlockingMs < 0 {
		errors = append(errors, "validation.max_blocking_ms must be non-negative")
	}
	if cfg.Validation.MaxBlockingMs > 120000 {
		errors = append(errors, "validation.max_blocking_ms must be less than 120000ms (2 minutes)")
	}
	if cfg.Validation.MaxRuleEvaluationMs < 0 {
		errors = append(errors, "validation.max_rule_evaluation_ms must be non-negative")
	}
	if cfg.Validation.MaxRuleEvaluationMs > 120000 {
		errors = append(errors, "validation.max_rule_evaluation_ms must be less than 120000ms (2 minutes)")
	}

	// Validate native tools
	if cfg.NativeTools.AuditLog.Enabled {
		validateRange(cfg.NativeTools.AuditLog.MaxEntries, 10, 500, "native_tools.audit_log.max_entries", &errors)
	}

	if cfg.NativeTools.AuditReport.Enabled {
		validateRange(cfg.NativeTools.AuditReport.MaxEntries, 10, 2_000, "native_tools.audit_report.max_entries", &errors)
		validateRange(cfg.NativeTools.AuditReport.TimeoutSeconds, 30, 300, "native_tools.audit_report.timeout_seconds", &errors)
	}

	// Validate logger.path - must be stdout, stderr, or a safe relative path
	if cfg.Logger.Path != "" && cfg.Logger.Path != "stdout" && cfg.Logger.Path != "stderr" {
		if err := ValidateRelativePath(cfg.Logger.Path); err != nil {
			errors = append(errors, fmt.Sprintf("logger.path: %s", err.Error()))
		}
	}

	// Validate audit.path - must be stdout, stderr, or a safe relative path
	if cfg.Audit.Path != "" && cfg.Audit.Path != "stdout" && cfg.Audit.Path != "stderr" {
		if err := ValidateRelativePath(cfg.Audit.Path); err != nil {
			errors = append(errors, fmt.Sprintf("audit.path: %s", err.Error()))
		}
	}

	// Validate CLI request validation config
	if cfg.CLIRequestValidation.Enabled && len(cfg.CLIRequestValidation.ValidateCommands) == 0 {
		errors = append(errors, configError("cli_request_validation.validate_commands",
			"cannot be empty when enabled=true; use [\"*\"] to validate all commands"))
	}

	// Return collected errors with contextual guidance
	if len(errors) > 0 {
		errMsg := fmt.Sprintf("configuration validation failed with %d error(s):\n", len(errors))
		for i, err := range errors {
			errMsg += fmt.Sprintf("  %d. %s\n", i+1, err)
		}

		// Add guidance about config file status and environment variables
		if !configFileFound {
			errMsg += "\nNote: No configuration file was found. This is acceptable if you intend to configure\n"
			errMsg += "the gateway entirely via environment variables (MAYBE_DONT_* prefix).\n"
			errMsg += "For example:\n"
			errMsg += "  - MAYBE_DONT_SERVER_TYPE=stdio\n"
			errMsg += "  - MAYBE_DONT_VALIDATION_AI_API_KEY=your-api-key\n"
			errMsg += "\nAlternatively, create a config file (maybe-dont.yaml) in one of these locations:\n"
			errMsg += "  - $XDG_CONFIG_HOME/maybe-dont/ (or ~/.config/maybe-dont/)\n"
		}
		return fmt.Errorf("%s", errMsg)
	}

	return nil
}

// GetLogger creates a new session-aware logger based on the configuration.
// logDir: the resolved log directory where log files should be written.
// If logger.path is "stdout" or "stderr", logs go directly there.
// Otherwise, logger.path is treated as a filename and resolved within logDir with rotation support.
func GetLogger(cfg *Config, logDir string) (*SessionLogger, error) {
	// Set log level
	level, err := zapcore.ParseLevel(cfg.Logger.Level)
	if err != nil {
		return nil, fmt.Errorf("invalid log level: %w", err)
	}

	// Set output based on configuration
	logPath := cfg.Logger.Path

	var core zapcore.Core
	encoderConfig := zap.NewProductionEncoderConfig()
	encoder := zapcore.NewJSONEncoder(encoderConfig)

	switch logPath {
	case "", "stderr":
		// Default to stderr
		core = zapcore.NewCore(encoder, zapcore.AddSync(os.Stderr), level)
	case "stdout":
		// Log to stdout
		core = zapcore.NewCore(encoder, zapcore.AddSync(os.Stdout), level)
	default:
		// Path is a filename - resolve it within logDir and use lumberjack for rotation
		fullPath := filepath.Join(logDir, logPath)

		// Fail fast: verify log directory exists and file is writable before proceeding
		// Lumberjack is lazy and wouldn't fail until first write, so we validate upfront
		if err := ensureFileWritable(fullPath); err != nil {
			return nil, fmt.Errorf("cannot write to log file %s: %w", fullPath, err)
		}

		lumberjackLogger := newLumberjackLogger(fullPath, cfg.Logger.Rotation)
		core = zapcore.NewCore(encoder, zapcore.AddSync(lumberjackLogger), level)
	}

	// Build the logger
	logger := zap.New(core)

	// Add logger type designation and wrap in SessionLogger
	zapLogger := logger.With(zap.String("logger", "application"))
	return NewSessionLogger(zapLogger), nil
}

func validateRange(value, min, max int, fieldName string, errors *[]string) {
	if value < min || value > max {
		*errors = append(*errors, fmt.Sprintf("%s is invalid. The value must be >= %d and <= %d", fieldName, min, max))
	}
}

// ValidateRelativePath validates that a path is safe for use as a relative path within a base directory.
// It allows subdirectories (e.g., "logs/audit.log") but prevents path traversal attacks.
//
// The function checks for:
// - Absolute paths (starting with / or drive letters on Windows)
// - Parent directory references (..)
// - Hidden files/directories (starting with .)
// - Null bytes and control characters
// - URL-encoded traversal attempts (%2e, %2f, etc.)
// - Unicode normalization attacks
// - Backslash usage (even on Unix, for consistency)
// - Empty path components (e.g., "foo//bar")
//
// Returns nil if the path is safe, or an error describing the issue.
func ValidateRelativePath(path string) error {
	if path == "" {
		return fmt.Errorf("path cannot be empty")
	}

	// Check for null bytes and control characters (can be used to bypass validation)
	for i, c := range path {
		if c == 0 {
			return fmt.Errorf("path contains null byte at position %d", i)
		}
		if c < 32 && c != '\t' {
			return fmt.Errorf("path contains control character at position %d", i)
		}
	}

	// Check for URL-encoded characters that could be used for traversal
	// Common encodings: %2e = '.', %2f = '/', %5c = '\', %00 = null
	lowerPath := strings.ToLower(path)
	encodedPatterns := []string{
		"%2e",    // .
		"%2f",    // /
		"%5c",    // \
		"%00",    // null
		"%252e",  // double-encoded .
		"%252f",  // double-encoded /
		"%c0%ae", // overlong UTF-8 encoding of .
		"%c0%af", // overlong UTF-8 encoding of /
		"%c1%9c", // overlong UTF-8 encoding of \
	}
	for _, pattern := range encodedPatterns {
		if strings.Contains(lowerPath, pattern) {
			return fmt.Errorf("path contains potentially malicious URL encoding: %s", pattern)
		}
	}

	// Normalize the path to handle any platform-specific quirks
	// filepath.Clean will normalize separators and collapse redundant components
	cleanPath := filepath.Clean(path)

	// Check for absolute paths
	if filepath.IsAbs(cleanPath) {
		return fmt.Errorf("absolute paths are not allowed")
	}

	// After cleaning, check if the path tries to escape the base directory
	// filepath.Clean converts ".." sequences, so we check the cleaned result
	if strings.HasPrefix(cleanPath, "..") {
		return fmt.Errorf("path cannot reference parent directory")
	}

	// Split the path and validate each component
	// Use both / and \ as separators to handle cross-platform issues
	// Replace backslashes with forward slashes for consistent handling
	normalizedPath := strings.ReplaceAll(path, "\\", "/")
	components := strings.Split(normalizedPath, "/")

	for i, component := range components {
		// Check for empty components (indicates double slashes or trailing slashes)
		if component == "" {
			if i == 0 {
				return fmt.Errorf("path cannot start with a separator")
			}
			// Allow trailing empty component (trailing slash)
			if i == len(components)-1 {
				continue
			}
			return fmt.Errorf("path contains empty component (consecutive separators)")
		}

		// Check for parent directory reference
		if component == ".." {
			return fmt.Errorf("path cannot contain '..' (parent directory reference)")
		}

		// Check for current directory reference (usually harmless but unnecessary)
		if component == "." {
			return fmt.Errorf("path cannot contain '.' (current directory reference)")
		}

		// Check for hidden files/directories (starting with .)
		if strings.HasPrefix(component, ".") {
			return fmt.Errorf("path cannot contain hidden files or directories (starting with '.')")
		}

		// Check for multiple consecutive dots (potential traversal variant)
		if strings.Contains(component, "...") {
			return fmt.Errorf("path contains suspicious dot sequence")
		}

		// Check for whitespace at start/end of component (can be used to bypass checks)
		if strings.TrimSpace(component) != component {
			return fmt.Errorf("path component cannot have leading or trailing whitespace")
		}

		// Check for Windows-specific issues
		// Colon is used for drive letters and NTFS alternate data streams
		if strings.Contains(component, ":") {
			return fmt.Errorf("path cannot contain colons")
		}
	}

	return nil
}

// ResolveAuditLogPath returns the full path to the audit log file.
// If audit.path is "stdout" or "stderr", it returns empty string (log goes to stdout/stderr).
// Otherwise, it returns the path resolved within logDir.
func ResolveAuditLogPath(cfg *Config, logDir string) string {
	auditPath := cfg.Audit.Path
	if auditPath == "stdout" || auditPath == "stderr" {
		return "" // Audit goes to stdout/stderr, no file path
	}
	if auditPath == "" {
		auditPath = "maybedont-audit.log"
	}
	return filepath.Join(logDir, auditPath)
}
