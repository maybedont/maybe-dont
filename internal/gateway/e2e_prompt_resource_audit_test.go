package gateway

// End-to-end tests for prompts/get and resources/read: they are audited but
// not policy-checked, and each downstream can hide them with expose_prompts
// and expose_resources.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// e2eDenyAllRules is an enforced CEL rule file that denies every tool call.
const e2eDenyAllRules = `rules:
  - name: deny-everything
    mcp_expression: "true"
    action: deny
    message: denied by e2e deny-everything rule
`

// e2ePromptArgSecret and e2eTemplateTokenSecret are fake secrets an agent
// sends in a prompt argument and a resource template URI.
const (
	e2ePromptArgSecret     = "FAKE_PROMPT_ARG_SECRET"
	e2eTemplateTokenSecret = "FAKE_SECRET"
)

// e2eDownstreamCall is one prompts/get or resources/read call through the
// gateway on the downstream named client.
type e2eDownstreamCall struct {
	name string
	// method is the audit entry's expected method.
	method string
	// call makes the request and returns an error if the agent got no content.
	call func(ctx context.Context, c *client.Client, client string) error
	// match is a substring of the call's audit line (the prefixed prompt name
	// or the URI as recorded).
	match func(client string) string
}

func getPrompt(ctx context.Context, c *client.Client, name string, args map[string]string) error {
	req := mcp.GetPromptRequest{}
	req.Params.Name = name
	req.Params.Arguments = args
	res, err := c.GetPrompt(ctx, req)
	if err != nil {
		return err
	}
	if len(res.Messages) == 0 {
		return errNoContent
	}
	return nil
}

func readResource(ctx context.Context, c *client.Client, uri string) error {
	req := mcp.ReadResourceRequest{}
	req.Params.URI = uri
	res, err := c.ReadResource(ctx, req)
	if err != nil {
		return err
	}
	if len(res.Contents) == 0 {
		return errNoContent
	}
	return nil
}

type noContentError struct{}

func (noContentError) Error() string { return "no content returned" }

var errNoContent error = noContentError{}

// e2ePromptResourceCalls covers prompts/get, a static resource read and a
// resource template read. The prompt argument and template token are fake
// secrets so tests can check include_argument_values.
var e2ePromptResourceCalls = []e2eDownstreamCall{
	{
		name:   "prompt get",
		method: "prompts/get",
		call: func(ctx context.Context, c *client.Client, client string) error {
			return getPrompt(ctx, c, client+"__greet", map[string]string{"name": e2ePromptArgSecret})
		},
		match: func(client string) string { return `"` + client + `__greet"` },
	},
	{
		name:   "resource read",
		method: "resources/read",
		call: func(ctx context.Context, c *client.Client, client string) error {
			return readResource(ctx, c, client+"__test://hello")
		},
		match: func(client string) string { return client + "__test://hello" },
	},
	{
		name:   "resource template read",
		method: "resources/read",
		call: func(ctx context.Context, c *client.Client, client string) error {
			return readResource(ctx, c, client+"__test://items/42?token="+e2eTemplateTokenSecret)
		},
		match: func(client string) string { return client + "__test://items/42" },
	},
}

// TestE2E_PromptAndResourceCallsWriteAuditEntry verifies that with an
// enforced deny-everything tool rule, a prompt get, a resource read and a
// resource template read still return content (prompts and resources are not
// policy-checked) and each writes exactly one audit entry: source=mcp, the
// method, a prompt or resource object, action=allow and no recommended_action
// or action_reason, since no policy ran.
func TestE2E_PromptAndResourceCallsWriteAuditEntry(t *testing.T) {
	gw := startE2EGatewayWithOptions(t, e2eGatewayOptions{
		downstreams: stdioDownstreamYAML(t, "local"),
		files:       map[string]string{"cel_request_rules.yaml": e2eDenyAllRules},
	})
	c := gw.connect(t, nil)

	for _, tt := range e2ePromptResourceCalls {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			require.NoError(t, tt.call(ctx, c, "local"))

			entries := waitForAuditEntries(t, gw, tt.match("local"), 1)
			entry := entries[0]
			assert.Equal(t, "mcp", entry["source"])
			assert.Equal(t, tt.method, entry["method"])
			assert.Equal(t, "allow", entry["action"])
			assert.NotContains(t, entry, "recommended_action", "no policy ran, so there is no recommendation")
			assert.NotContains(t, entry, "action_reason")
			assert.NotContains(t, entry, "downstream_error")
			assert.NotContains(t, entry, "tool", "prompts and resources don't overload the tool object")
			assert.NotContains(t, entry, "request_validation")

			if tt.method == "prompts/get" {
				prompt := entry["prompt"].(map[string]any)
				assert.Equal(t, "local__greet", prompt["name"])
				assert.Equal(t, "local", prompt["client"])
				assert.Equal(t, map[string]any{"name": e2ePromptArgSecret}, prompt["arguments"], "include_argument_values defaults to true")
				assert.NotContains(t, entry, "resource")
			} else {
				resource := entry["resource"].(map[string]any)
				assert.True(t, strings.HasPrefix(resource["uri"].(string), tt.match("local")), "uri %v", resource["uri"])
				assert.Equal(t, "local", resource["client"])
				assert.NotContains(t, entry, "prompt")
			}
		})
	}

	// Tool calls keep their entries, now with method=tools/call.
	t.Run("tool call entry carries method", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, _ = callTool(ctx, c, "local__echo", map[string]any{"message": "hi"})
		entry := waitForAuditEntries(t, gw, `"local__echo"`, 1)[0]
		assert.Equal(t, "tools/call", entry["method"])
		assert.Equal(t, "mcp", entry["source"])
		assert.Equal(t, "deny", entry["action"])
		assert.Equal(t, "deny", entry["recommended_action"])
		assert.Equal(t, "request_policy", entry["action_reason"])
		tool := entry["tool"].(map[string]any)
		assert.Equal(t, "local__echo", tool["prefixed_name"])
		assert.Equal(t, "echo", tool["name"])
		assert.Equal(t, "local", tool["client"])
		assert.NotContains(t, entry, "prompt")
		assert.NotContains(t, entry, "resource")
	})
}

// TestE2E_PromptAndResourceArgumentValues verifies that prompt arguments and
// resource URIs follow audit.include_argument_values: recorded as sent when
// true, and when false the argument values are redacted and the URI is
// recorded without its query string, so the fake secrets never reach the log.
func TestE2E_PromptAndResourceArgumentValues(t *testing.T) {
	tests := []struct {
		name          string
		audit         string
		wantArgs      map[string]any
		wantURI       string
		wantSecretsIn bool
	}{
		{
			name:          "include_argument_values true",
			audit:         "  include_argument_values: true\n",
			wantArgs:      map[string]any{"name": e2ePromptArgSecret},
			wantURI:       "local__test://items/42?token=" + e2eTemplateTokenSecret,
			wantSecretsIn: true,
		},
		{
			name:     "include_argument_values false",
			audit:    "  include_argument_values: false\n",
			wantArgs: map[string]any{"name": "[redacted]"},
			wantURI:  "local__test://items/42",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gw := startE2EGatewayWithOptions(t, e2eGatewayOptions{
				downstreams: stdioDownstreamYAML(t, "local"),
				audit:       tt.audit,
			})
			c := gw.connect(t, nil)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()

			for _, call := range e2ePromptResourceCalls {
				require.NoError(t, call.call(ctx, c, "local"), call.name)
			}

			prompt := waitForAuditEntries(t, gw, `"local__greet"`, 1)[0]["prompt"].(map[string]any)
			assert.Equal(t, tt.wantArgs, prompt["arguments"])

			resource := waitForAuditEntries(t, gw, "local__test://items/42", 1)[0]["resource"].(map[string]any)
			assert.Equal(t, tt.wantURI, resource["uri"])

			raw, err := os.ReadFile(gw.auditPath)
			require.NoError(t, err)
			for _, secret := range []string{e2ePromptArgSecret, e2eTemplateTokenSecret} {
				if tt.wantSecretsIn {
					assert.Contains(t, string(raw), secret)
				} else {
					assert.NotContains(t, string(raw), secret, "audit log leaks %q", secret)
				}
			}
		})
	}
}

// TestE2E_PromptAndResourceDownstreamFailureWritesAuditEntry verifies that a
// prompt get, resource read or template read that can't reach the downstream
// still writes exactly one entry, with action=allow and a downstream_error
// class, and no downstream address, URL secret or error text. The gateway
// runs with include_argument_values false, since the agent's fake prompt
// argument and URI token would otherwise be recorded as sent.
func TestE2E_PromptAndResourceDownstreamFailureWritesAuditEntry(t *testing.T) {
	startGateway := func(t *testing.T, downstreams string) *e2eGateway {
		return startE2EGatewayWithOptions(t, e2eGatewayOptions{
			downstreams: downstreams,
			audit:       "  include_argument_values: false\n",
		})
	}
	scenarios := []struct {
		name string
		// setup returns a gateway and client whose next prompt or resource
		// call to "remote" fails, and the downstream's address.
		setup     func(t *testing.T) (*e2eGateway, *client.Client, string)
		wantClass string
	}{
		{
			name: "downstream closes after connect",
			setup: func(t *testing.T) (*e2eGateway, *client.Client, string) {
				ts, yaml := startSecretURLDownstream(t, "remote", false)
				gw := startGateway(t, yaml)
				c := gw.connect(t, nil)
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				_, err := callTool(ctx, c, "remote__echo", map[string]any{"message": "hi"})
				require.NoError(t, err, "call before the downstream closed")
				ts.CloseClientConnections()
				ts.Close()
				return gw, c, ts.Listener.Addr().String()
			},
			wantClass: "call",
		},
		{
			name: "connect refused on a new session",
			setup: func(t *testing.T) (*e2eGateway, *client.Client, string) {
				ts, yaml := startSecretURLDownstream(t, "remote", false)
				gw := startGateway(t, yaml)
				ts.CloseClientConnections()
				ts.Close()
				return gw, gw.connect(t, nil), ts.Listener.Addr().String()
			},
			wantClass: "connect",
		},
	}
	for _, sc := range scenarios {
		for _, call := range e2ePromptResourceCalls {
			t.Run(sc.name+"/"+call.name, func(t *testing.T) {
				gw, c, addr := sc.setup(t)
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()

				require.Error(t, call.call(ctx, c, "remote"))

				entry := waitForAuditEntries(t, gw, call.match("remote"), 1)[0]
				assert.Equal(t, "mcp", entry["source"])
				assert.Equal(t, call.method, entry["method"])
				assert.Equal(t, "allow", entry["action"])
				assert.NotContains(t, entry, "recommended_action")
				assert.NotContains(t, entry, "action_reason")
				assert.Equal(t, sc.wantClass, entry["downstream_error"])
				requireSafeAuditEntry(t, entry, addr)
			})
		}
	}
}

// TestE2E_GetAuditLogPromptAndResourceEntries verifies that get_audit_log
// returns prompt and resource entries, filters them by method, includes them
// under source=mcp and matches the client filter against their client.
func TestE2E_GetAuditLogPromptAndResourceEntries(t *testing.T) {
	gw := startE2EGateway(t, stdioDownstreamYAML(t, "local"))
	c := gw.connect(t, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	for _, call := range e2ePromptResourceCalls {
		require.NoError(t, call.call(ctx, c, "local"), call.name)
	}
	_, err := callTool(ctx, c, "local__echo", map[string]any{"message": "hi"})
	require.NoError(t, err)
	waitForAuditEntries(t, gw, `"local__echo"`, 1)

	tests := []struct {
		name        string
		filter      map[string]any
		wantMethods []string
	}{
		{name: "method prompts/get", filter: map[string]any{"method": "prompts/get"}, wantMethods: []string{"prompts/get"}},
		{name: "method resources/read", filter: map[string]any{"method": "resources/read"}, wantMethods: []string{"resources/read", "resources/read"}},
		{name: "method tools/call", filter: map[string]any{"method": "tools/call"}, wantMethods: []string{"tools/call"}},
		{name: "source mcp includes all", filter: map[string]any{"source": "mcp"}, wantMethods: []string{"tools/call", "resources/read", "resources/read", "prompts/get"}},
		{name: "client matches prompt and resource client", filter: map[string]any{"client": "local"}, wantMethods: []string{"tools/call", "resources/read", "resources/read", "prompts/get"}},
		{name: "tool_name excludes prompts and resources", filter: map[string]any{"tool_name": "local__"}, wantMethods: []string{"tools/call"}},
		{name: "status success includes them", filter: map[string]any{"status": "success", "method": "resources/read"}, wantMethods: []string{"resources/read", "resources/read"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := callTool(ctx, c, ToolGetAuditLog, map[string]any{"time_range": "all", "filter": tt.filter})
			require.NoError(t, err)
			require.False(t, res.IsError, toolText(t, res))
			var resp AuditLogResponse
			require.NoError(t, json.Unmarshal([]byte(toolText(t, res)), &resp))
			methods := make([]string, 0, len(resp.Entries))
			for _, e := range resp.Entries {
				methods = append(methods, e.Audit.Method)
			}
			assert.ElementsMatch(t, tt.wantMethods, methods)
		})
	}

	t.Run("invalid method is rejected", func(t *testing.T) {
		res, err := callTool(ctx, c, ToolGetAuditLog, map[string]any{"filter": map[string]any{"method": "tools/list"}})
		require.NoError(t, err)
		require.True(t, res.IsError)
		assert.Contains(t, toolText(t, res), "invalid method")
	})
}

// TestE2E_ExposePromptsAndResources verifies that expose_prompts: false and
// expose_resources: false hide a downstream's prompts, resources and resource
// templates from the list calls, that a direct get or read of them fails as
// unknown without writing an audit entry, and that a downstream left at the
// default keeps all of them.
func TestE2E_ExposePromptsAndResources(t *testing.T) {
	closed := stdioDownstreamYAML(t, "closed") + "    expose_prompts: false\n    expose_resources: false\n"
	gw := startE2EGateway(t, stdioDownstreamYAML(t, "open")+closed)
	c := gw.connect(t, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	prompts, err := c.ListPrompts(ctx, mcp.ListPromptsRequest{})
	require.NoError(t, err)
	var promptNames []string
	for _, p := range prompts.Prompts {
		promptNames = append(promptNames, p.Name)
	}
	assert.Equal(t, []string{"open__greet"}, promptNames)

	resources, err := c.ListResources(ctx, mcp.ListResourcesRequest{})
	require.NoError(t, err)
	var resourceURIs []string
	for _, r := range resources.Resources {
		resourceURIs = append(resourceURIs, r.URI)
	}
	assert.Equal(t, []string{"open__test://hello"}, resourceURIs)

	templates, err := c.ListResourceTemplates(ctx, mcp.ListResourceTemplatesRequest{})
	require.NoError(t, err)
	var templateURIs []string
	for _, tmpl := range templates.ResourceTemplates {
		templateURIs = append(templateURIs, tmpl.URITemplate.Raw())
	}
	assert.Equal(t, []string{"open__" + e2eResourceTemplate}, templateURIs)

	for _, call := range e2ePromptResourceCalls {
		t.Run(call.name, func(t *testing.T) {
			require.NoError(t, call.call(ctx, c, "open"), "default exposes it")
			require.Error(t, call.call(ctx, c, "closed"), "expose false hides it")
			waitForAuditEntries(t, gw, call.match("open"), 1)
			assert.Empty(t, gw.auditEntries(t, call.match("closed")), "the SDK rejects the call before the gateway sees it")
		})
	}

	// Tools are unaffected.
	_, err = callTool(ctx, c, "closed__echo", map[string]any{"message": "hi"})
	require.NoError(t, err)
}

// TestE2E_ExposeFalseEverywhereDropsCapabilities verifies that when no
// downstream exposes prompts or resources the gateway doesn't advertise the
// prompts or resources capability.
func TestE2E_ExposeFalseEverywhereDropsCapabilities(t *testing.T) {
	gw := startE2EGateway(t, stdioDownstreamYAML(t, "closed")+"    expose_prompts: false\n    expose_resources: false\n")
	c := gw.connect(t, nil)
	caps := c.GetServerCapabilities()
	assert.Nil(t, caps.Prompts)
	assert.Nil(t, caps.Resources)
	assert.NotNil(t, caps.Tools)
}

// TestE2E_TemplateOnlyDownstreamAdvertisesResources verifies that a
// downstream with resource templates but no plain resources gets the same
// resources capability as one with plain resources, listChanged included,
// and that an agent can list the templates and read through them. The SDK
// adds a bare resources capability on its own when a template is registered,
// so listChanged is what shows the gateway declared it.
func TestE2E_TemplateOnlyDownstreamAdvertisesResources(t *testing.T) {
	downstream := server.NewMCPServer("templates-only", "1.0.0", server.WithResourceCapabilities(false, false))
	downstream.AddResourceTemplate(mcp.NewResourceTemplate(e2eResourceTemplate, "item"),
		func(_ context.Context, req mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
			return []mcp.ResourceContents{mcp.TextResourceContents{URI: req.Params.URI, MIMEType: "text/plain", Text: "templated item"}}, nil
		},
	)
	ts := httptest.NewServer(server.NewStreamableHTTPServer(downstream))
	t.Cleanup(ts.Close)

	gw := startE2EGateway(t, fmt.Sprintf("  tmpl:\n    type: http\n    url: %q\n", ts.URL+"/mcp"))
	c := gw.connect(t, nil)
	caps := c.GetServerCapabilities()
	require.NotNil(t, caps.Resources, "resources capability not advertised")
	assert.True(t, caps.Resources.ListChanged, "resources capability not declared by the gateway")

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	templates, err := c.ListResourceTemplates(ctx, mcp.ListResourceTemplatesRequest{})
	require.NoError(t, err)
	require.Len(t, templates.ResourceTemplates, 1)

	readReq := mcp.ReadResourceRequest{}
	readReq.Params.URI = "tmpl__test://items/42"
	read, err := c.ReadResource(ctx, readReq)
	require.NoError(t, err)
	require.Len(t, read.Contents, 1)
	assert.Equal(t, "templated item", read.Contents[0].(mcp.TextResourceContents).Text)
}
