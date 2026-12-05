package gateway

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/maybedont/maybe-dont/internal/config"
)

// TestRedactResourceURI verifies that resource URIs recorded with
// include_argument_values false lose their query string, fragment and
// userinfo, where templated URIs carry tokens, for any scheme. An '@' that
// could end userinfo, even one after a '/', '?' or '#' that a password may
// hold, drops everything before it and keeps only the host after it. Only an
// '@' starting a path segment is ordinary.
func TestRedactResourceURI(t *testing.T) {
	tests := []struct {
		name string
		uri  string
		want string
	}{
		{name: "no secrets", uri: "test://items/42", want: "test://items/42"},
		{name: "query token", uri: "test://items/42?token=FAKE_SECRET", want: "test://items/42"},
		{name: "fragment", uri: "file:///notes.txt#FAKE_SECRET", want: "file:///notes.txt"},
		{name: "userinfo", uri: "https://user:FAKE_SECRET@host.example/path", want: "https://host.example/path"},
		{name: "userinfo without path", uri: "custom://FAKE_SECRET@host?x=1", want: "custom://host"},
		{name: "userinfo-looking at sign in a path segment keeps only the host after it", uri: "https://user/name:FAKE@host/x", want: "https://host"},
		{name: "at sign inside a later path segment keeps only the text after it", uri: "mail://box/user@example.com", want: "mail://example.com"},
		{name: "password with slash", uri: "s3://AKIAFAKE:ghp_FAKE/rest@bucket/key", want: "s3://bucket"},
		{name: "password with question mark", uri: "https://user:pa?ss@host/x", want: "https://host"},
		{name: "password with hash", uri: "https://user:pa#ss@host/x", want: "https://host"},
		{name: "at sign in query", uri: "test://items/42?owner=a@FAKE", want: "test://FAKE"},
		{name: "at sign starting a path segment kept", uri: "npm://registry/@scope/pkg", want: "npm://registry/@scope/pkg"},
		{name: "password ending in slash", uri: "s3://AKIAFAKE:FAKEPASS/@bucket/key", want: "s3://bucket"},
		{name: "host with port then scoped path kept", uri: "npm://registry:8080/@scope/pkg", want: "npm://registry:8080/@scope/pkg"},
		{name: "ipv6 host then scoped path kept", uri: "npm://[::1]/@scope/pkg", want: "npm://[::1]/@scope/pkg"},
		{name: "ipv6 host with port then scoped path kept", uri: "npm://[::1]:8080/@scope/pkg", want: "npm://[::1]:8080/@scope/pkg"},
		{name: "opaque uri with query", uri: "urn:item:42?token=FAKE_SECRET", want: "urn:item:42"},
		{name: "opaque uri with userinfo", uri: "custom:FAKE@host", want: "custom:"},
		{name: "opaque mailto with password", uri: "mailto:user:FAKE@host", want: "mailto:"},
		{name: "opaque uri with question mark in password", uri: "custom:user:pa?FAKE@host", want: "custom:"},
		{name: "unparseable uri", uri: "weird uri with spaces?token=FAKE_SECRET", want: "weird uri with spaces"},
		{name: "empty", uri: "", want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, redactResourceURI(tt.uri))
		})
	}
}

// TestOnRequestInitialization_StaleSessionLogRedactsURI verifies that the
// stale-session debug log never carries a resource URI's query token, while
// tool and prompt names are logged as sent. The error returned to the caller
// is unchanged.
func TestOnRequestInitialization_StaleSessionLogRedactsURI(t *testing.T) {
	tests := []struct {
		name       string
		method     string
		params     map[string]any
		wantLogged string
		forbidden  string
	}{
		{
			name:       "resource template read",
			method:     "resources/read",
			params:     map[string]any{"uri": "github__test://items/42?token=FAKE_SECRET"},
			wantLogged: "github__test://items/42",
			forbidden:  "FAKE_SECRET",
		},
		{
			name:       "resource read with userinfo",
			method:     "resources/read",
			params:     map[string]any{"uri": "github__https://user:FAKE_SECRET@host/x"},
			wantLogged: "github__https://host/x",
			forbidden:  "FAKE_SECRET",
		},
		{
			name:       "resource read with slash in password",
			method:     "resources/read",
			params:     map[string]any{"uri": "github__s3://AKIAFAKE:ghp_FAKE/rest@bucket/key"},
			wantLogged: "github__s3://bucket",
			forbidden:  "FAKE",
		},
		{
			name:       "tool call",
			method:     "tools/call",
			params:     map[string]any{"name": "github__list_pull_requests"},
			wantLogged: "github__list_pull_requests",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			core, logs := observer.New(zapcore.DebugLevel)
			logger := config.NewSessionLogger(zap.New(core))

			cm := NewClientManager(ctx, logger)
			defer func() { _ = cm.Close(ctx) }()
			require.NoError(t, cm.InitializeClients(ctx, map[string]config.ClientConfig{
				"github": {Type: "http", URL: "https://api.github.com"},
			}))
			g := &Gateway{clientManager: cm, logger: logger}
			ctxWithSession := server.NewMCPServer("test", "1.0.0").WithContext(ctx, &mockClientSession{sessionID: "stale-session"})

			msg, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": tt.method, "params": tt.params})
			require.NoError(t, err)
			hookErr := g.onRequestInitialization(ctxWithSession, 1, json.RawMessage(msg))
			require.True(t, IsSessionExpiredError(hookErr), "got %v", hookErr)

			stale := logs.FilterMessageSnippet("Stale session").All()
			require.Len(t, stale, 1)
			assert.Equal(t, tt.wantLogged, stale[0].ContextMap()["tool_name"])
			if tt.forbidden != "" {
				for _, entry := range logs.All() {
					raw, err := json.Marshal(entry.ContextMap())
					require.NoError(t, err)
					assert.NotContains(t, entry.Message+string(raw), tt.forbidden, "log %q leaks the token", entry.Message)
				}
			}
		})
	}
}
