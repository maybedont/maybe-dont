package gateway

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestRedactResourceURI verifies that resource URIs recorded with
// include_argument_values false lose their query string, fragment and
// userinfo, where templated URIs carry tokens, for any scheme, and keep
// everything else.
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
		{name: "at sign in path kept", uri: "mail://box/user@example.com", want: "mail://box/user@example.com"},
		{name: "opaque uri with query", uri: "urn:item:42?token=FAKE_SECRET", want: "urn:item:42"},
		{name: "unparseable uri", uri: "weird uri with spaces?token=FAKE_SECRET", want: "weird uri with spaces"},
		{name: "empty", uri: "", want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, redactResourceURI(tt.uri))
		})
	}
}
