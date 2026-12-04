package redact

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestText verifies that Text removes every kind of credential it knows
// about (URL userinfo, query and fragment for any scheme; Bearer and Basic
// tokens; Authorization header values; key=value pairs with a secret-looking
// key; JSON fields with a secret-looking key; well-known token prefixes),
// and that ordinary error text, including URLs with no credentials, comes
// through unchanged.
func TestText(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		// URLs
		{
			name: "configured URL with query",
			in:   `Post "http://127.0.0.1:1/mcp?token=SECRET": dial tcp 127.0.0.1:1: connect: connection refused`,
			want: `Post "http://127.0.0.1:1/mcp": dial tcp 127.0.0.1:1: connect: connection refused`,
		},
		{
			name: "AI endpoint with api-key query param",
			in:   `Post "http://127.0.0.1:1/v1/chat?api-key=FAKE_SECRET&api-version=2024": connection refused`,
			want: `Post "http://127.0.0.1:1/v1/chat": connection refused`,
		},
		{
			name: "user and password as net/http masks them",
			in:   `Post "http://user:***@host.example/mcp?token=SECRET": EOF`,
			want: `Post "http://host.example/mcp": EOF`,
		},
		{
			name: "user and password",
			in:   `https://user:SECRET@host.example/mcp`,
			want: `https://host.example/mcp`,
		},
		{
			name: "user-only token on an SSE endpoint",
			in:   `Post "https://SECRET@host.example/messages/?session_id=abc": EOF`,
			want: `Post "https://host.example/messages/": EOF`,
		},
		{
			name: "redirect target with trailing slash",
			in:   `Post "http://host.example/mcp/?token=SECRET": unexpected EOF`,
			want: `Post "http://host.example/mcp/": unexpected EOF`,
		},
		{
			name: "quoted token with a quote, backslash and non-printable",
			in:   fmt.Sprintf("Post %q: EOF", "http://host.example/mcp?token=SE\"C\\R\x00ET"),
			want: `Post "http://host.example/mcp": EOF`,
		},
		{
			name: "quoted userinfo with a quote",
			in:   fmt.Sprintf("Post %q: EOF", "http://us\"er:SECRET@host.example/mcp"),
			want: `Post "http://host.example/mcp": EOF`,
		},
		{
			name: "slash in userinfo",
			in:   `https://us/er:SECRET@host.example/mcp`,
			want: `https://us`,
		},
		{
			name: "user-only token with a slash",
			in:   `https://to/ken@host.example/mcp`,
			want: `https://to`,
		},
		{
			name: "@ at the start of a path segment",
			in:   `https://host/users/@me?t=SECRET`,
			want: `https://host/users/@me`,
		},
		{
			name: "scoped path unchanged",
			in:   `https://mcp.example/@org/mcp`,
			want: `https://mcp.example/@org/mcp`,
		},
		{
			name: "@ inside a path segment drops the path",
			in:   `https://host.example/users/a@b.example/SECRET`,
			want: `https://host.example`,
		},
		{
			name: "space in quoted userinfo",
			in:   `parse "https://user:pa ss@h/x?t=SECRET": net/url: invalid userinfo`,
			want: `parse "https://h/x": net/url: invalid userinfo`,
		},
		{
			name: "space in quoted query",
			in:   `Get "http://127.0.0.1:1/x?t=SE CRET": connection refused`,
			want: `Get "http://127.0.0.1:1/x": connection refused`,
		},
		{
			name: "fragment",
			in:   `GET https://host.example/sse#SECRET failed`,
			want: `GET https://host.example/sse failed`,
		},
		{
			name: "upper-case scheme",
			in:   `HTTPS://user:SECRET@host.example/mcp?token=SECRET`,
			want: `HTTPS://host.example/mcp`,
		},
		{
			name: "multiple URLs",
			in:   `redirect from https://a.example/x?t=SECRET to http://SECRET@b.example/y#SECRET`,
			want: `redirect from https://a.example/x to http://b.example/y`,
		},
		{
			name: "websocket URL in unsupported scheme error",
			in:   `Post "wss://host.example/mcp?token=SECRET": unsupported protocol scheme "wss"`,
			want: `Post "wss://host.example/mcp": unsupported protocol scheme "wss"`,
		},
		{
			name: "bare non-http scheme with userinfo",
			in:   `dial ftp://user:SECRET@host.example/files failed`,
			want: `dial ftp://host.example/files failed`,
		},
		{
			name: "URL without credentials keeps host and path",
			in:   `Post "https://api.openai.com/v1/chat/completions": EOF`,
			want: `Post "https://api.openai.com/v1/chat/completions": EOF`,
		},
		{
			name: "scheme only",
			in:   `use http:// or https://`,
			want: `use http:// or https://`,
		},

		// Authorization schemes and headers
		{
			name: "bearer token in a response body",
			in:   `Bad credentials: Bearer ghp_SECRET123`,
			want: `Bad credentials: Bearer [REDACTED]`,
		},
		{
			name: "lower-case bearer with a JWT",
			in:   `got bearer eyJhbGciOi.SECRET.sig in request`,
			want: `got bearer [REDACTED] in request`,
		},
		{
			name: "long lower-case bearer token",
			in:   `Bad credentials: Bearer abcdefghijklmnopqrstuvwxyz`,
			want: `Bad credentials: Bearer [REDACTED]`,
		},
		{
			name: "long lower-case basic credential",
			in:   `sent basic abcdefghijklmnopqrstuvwxyz to proxy`,
			want: `sent basic [REDACTED] to proxy`,
		},
		{
			name: "basic credentials",
			in:   `sent Basic dXNlcjpTRUNSRVQ= to proxy`,
			want: `sent Basic [REDACTED] to proxy`,
		},
		{
			name: "authorization header value",
			in:   "echoed headers: Authorization: SECRETTOKEN\nHost: x",
			want: "echoed headers: Authorization: [REDACTED]\nHost: x",
		},
		{
			name: "authorization header with scheme",
			in:   `Authorization: Bearer SECRETTOKEN`,
			want: `Authorization: Bearer [REDACTED]`,
		},
		{
			name: "authorization JSON field",
			in:   `{"headers":{"Authorization":"Token SECRETTOKEN"}}`,
			want: `{"headers":{"Authorization":"Token [REDACTED]"}}`,
		},

		// key=value pairs
		{
			name: "token pair",
			in:   `rejected token=SECRET for client`,
			want: `rejected token=[REDACTED] for client`,
		},
		{
			name: "form body with several secret keys",
			in:   `api_key=SECRET&user=bob&password=SECRET&client_secret=SECRET`,
			want: `api_key=[REDACTED]&user=bob&password=[REDACTED]&client_secret=[REDACTED]`,
		},
		{
			name: "api-key and key pairs",
			in:   `api-key=SECRET apikey=SECRET key=SECRET access_token=SECRET`,
			want: `api-key=[REDACTED] apikey=[REDACTED] key=[REDACTED] access_token=[REDACTED]`,
		},
		{
			name: "upper-case key",
			in:   `API_KEY=SECRET`,
			want: `API_KEY=[REDACTED]`,
		},
		{
			name: "double-quoted value",
			in:   `login failed: password="hunter2FAKE" for bob`,
			want: `login failed: password="[REDACTED]" for bob`,
		},
		{
			name: "single-quoted value",
			in:   `api_key='FAKEKEY123456789' rejected`,
			want: `api_key='[REDACTED]' rejected`,
		},
		{
			name: "quoted value with spaces",
			in:   `token="FAKE TOKEN WITH SPACE", user=bob`,
			want: `token="[REDACTED]", user=bob`,
		},
		{
			name: "unbalanced quote",
			in:   `token="FAKETOKEN`,
			want: `token="[REDACTED]`,
		},
		{
			name: "unquoted value stops at delimiters as before",
			in:   `password=hunter2FAKE,next secret=FAKE;tail key=FAKE}`,
			want: `password=[REDACTED],next secret=[REDACTED];tail key=[REDACTED]}`,
		},
		{
			name: "JSON secret field",
			in:   `{"error":"bad key","api_key":"SECRET","token": "SECRET"}`,
			want: `{"error":"bad key","api_key":"[REDACTED]","token": "[REDACTED]"}`,
		},

		// Known token prefixes
		{
			name: "openai key",
			in:   `Incorrect API key provided: sk-proj-SECRET123.`,
			want: `Incorrect API key provided: [REDACTED].`,
		},
		{
			name: "github tokens",
			in:   `tokens ghp_SECRET1 gho_SECRET2 github_pat_SECRET_3`,
			want: `tokens [REDACTED] [REDACTED] [REDACTED]`,
		},
		{
			name: "slack tokens",
			in:   `xoxb-123-SECRET and xoxp-456-SECRET`,
			want: `[REDACTED] and [REDACTED]`,
		},
		{
			name: "aws access key id",
			in:   `access key AKIASECRETSECRET12 is invalid`,
			want: `access key [REDACTED] is invalid`,
		},

		// Ordinary text that must not change
		{
			name: "no URL",
			in:   `failed to initialize MCP server: connection refused`,
			want: `failed to initialize MCP server: connection refused`,
		},
		{
			name: "short word",
			in:   `x`,
			want: `x`,
		},
		{
			name: "empty",
			in:   ``,
			want: ``,
		},
		{
			name: "english use of basic and bearer",
			in:   `basic authentication is not supported; bearer token missing`,
			want: `basic authentication is not supported; bearer token missing`,
		},
		{
			name: "words containing secret-looking substrings",
			in:   `monkey=banana task-runner disk-cache tokenizer failed`,
			want: `monkey=banana task-runner disk-cache tokenizer failed`,
		},
		{
			name: "provider error message",
			in:   `auth_error: authentication failed (HTTP 401)`,
			want: `auth_error: authentication failed (HTTP 401)`,
		},
		{
			name: "json parse error",
			in:   `invalid character 'x' looking for beginning of value`,
			want: `invalid character 'x' looking for beginning of value`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Text(tt.in)
			assert.Equal(t, tt.want, got)
			assert.NotContains(t, got, "SECRET")
			assert.NotContains(t, got, "CRET")
		})
	}
}

// TestURL verifies that URL keeps scheme, host and path of an absolute http
// or https URL and drops userinfo, query and fragment, and returns "" for
// anything it can't be sure is free of credentials.
func TestURL(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"plain https", "https://api.example.com/mcp/", "https://api.example.com/mcp/"},
		{"userinfo, query and fragment", "https://user:SECRET@host.example/mcp?token=SECRET#SECRET", "https://host.example/mcp"},
		{"force query", "http://host.example/mcp?", "http://host.example/mcp"},
		{"non-http scheme", "ftp://host.example/SECRET", ""},
		{"websocket scheme", "wss://host.example/mcp?token=SECRET", ""},
		{"scheme-less userinfo", "user:SECRET@host.example/mcp", ""},
		{"no host", "https:///mcp?token=SECRET", ""},
		{"unparseable", "https://user:pass@host.example/%zz?token=SECRET", ""},
		{"empty", "", ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, URL(tt.in))
		})
	}
}

// TestError verifies that Error returns an error whose text is redacted,
// that it drops the original chain (so errors.As can't reach the raw text),
// and that context errors are still recognized with errors.Is.
func TestError(t *testing.T) {
	tests := []struct {
		name    string
		err     error
		want    string
		wantIs  error
		wantNil bool
	}{
		{
			name:    "nil stays nil",
			err:     nil,
			wantNil: true,
		},
		{
			name: "plain error",
			err:  errors.New(`Post "http://h/x?key=SECRET": connection refused`),
			want: `Post "http://h/x": connection refused`,
		},
		{
			name:   "deadline exceeded is kept",
			err:    fmt.Errorf(`Post "http://h/x?key=SECRET": %w`, context.DeadlineExceeded),
			want:   `Post "http://h/x": context deadline exceeded`,
			wantIs: context.DeadlineExceeded,
		},
		{
			name:   "canceled is kept",
			err:    fmt.Errorf(`Post "http://h/x?key=SECRET": %w`, context.Canceled),
			want:   `Post "http://h/x": context canceled`,
			wantIs: context.Canceled,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Error(tt.err)
			if tt.wantNil {
				assert.NoError(t, got)
				return
			}
			assert.EqualError(t, got, tt.want)
			if tt.wantIs != nil {
				assert.ErrorIs(t, got, tt.wantIs)
			}
			for e := got; e != nil; e = errors.Unwrap(e) {
				assert.NotContains(t, e.Error(), "SECRET")
			}
		})
	}
}

// TestSecrets verifies that Secrets removes configured values verbatim,
// wherever they appear and whatever surrounds them (header-form echoes such
// as "api-key: <value>" that no pattern recognizes), skips values too short
// to replace safely, prefers the longer of two overlapping values, still
// applies the pattern redaction, and that its Error keeps context errors.
func TestSecrets(t *testing.T) {
	const hexKey = "0123456789abcdef0123456789abcdef"
	tests := []struct {
		name    string
		values  []string
		in      string
		want    string
		absent  []string
		present []string
	}{
		{
			name:   "header-form echo of an Azure-style key",
			values: []string{hexKey},
			in:     "echoed api-key: " + hexKey + " back",
			want:   "echoed api-key: [REDACTED] back",
			absent: []string{hexKey},
		},
		{
			name:   "bare query param value",
			values: []string{"FAKEQUERYVALUE0123"},
			in:     "signature FAKEQUERYVALUE0123 rejected",
			want:   "signature [REDACTED] rejected",
			absent: []string{"FAKEQUERYVALUE0123"},
		},
		{
			name:   "overlapping values replace the longer one whole",
			values: []string{"FAKE_SECRET", "FAKE_SECRET_LONGER"},
			in:     "x FAKE_SECRET_LONGER y FAKE_SECRET z",
			want:   "x [REDACTED] y [REDACTED] z",
			absent: []string{"FAKE_SECRET", "LONGER"},
		},
		{
			name:    "short and empty values are skipped",
			values:  []string{"", "2024", "v1"},
			in:      "api-version 2024 on v1",
			want:    "api-version 2024 on v1",
			present: []string{"2024"},
		},
		{
			name:   "patterns still apply",
			values: []string{hexKey},
			in:     `Post "https://h/x?k=FAKE_SECRET": Bearer ghp_FAKE`,
			want:   `Post "https://h/x": Bearer [REDACTED]`,
			absent: []string{"FAKE_SECRET", "ghp_FAKE"},
		},
		{
			name: "no values",
			in:   "plain text",
			want: "plain text",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			secrets := NewSecrets(tt.values...)
			got := secrets.Text(tt.in)
			assert.Equal(t, tt.want, got)
			for _, a := range tt.absent {
				assert.NotContains(t, got, a)
				assert.NotContains(t, secrets.Error(errors.New(tt.in)).Error(), a)
			}
			for _, p := range tt.present {
				assert.Contains(t, got, p)
			}
		})
	}

	t.Run("error keeps context errors", func(t *testing.T) {
		err := NewSecrets(hexKey).Error(fmt.Errorf("key %s: %w", hexKey, context.DeadlineExceeded))
		assert.ErrorIs(t, err, context.DeadlineExceeded)
		assert.NotContains(t, err.Error(), hexKey)
	})
}
