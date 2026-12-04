// Package redact removes credentials from text before it is logged, written
// to the audit log or returned to a caller.
//
// Error text from net/http, mcp-go and AI providers can carry credentials in
// several places: the request URL (userinfo, query string), a response body
// that echoes an Authorization header or an API key, or a form-encoded
// key=value pair. Text strips all of them, so callers pass any error text
// that may reach a log or a caller through it rather than trying to predict
// which values are secret.
package redact

import (
	"context"
	"errors"
	"net/url"
	"regexp"
	"strings"
)

// Placeholder replaces a removed credential.
const Placeholder = "[REDACTED]"

// urlPattern matches a URL with any scheme. A URL in double quotes, as Go's
// %q prints it in *url.Error and url.Parse errors, runs to the closing quote,
// with backslash escapes and spaces inside it; the quotes are part of the
// match. A bare URL runs to whitespace, a quote or an angle bracket.
var urlPattern = regexp.MustCompile(`"[a-zA-Z][a-zA-Z0-9+.-]*://(?:\\.|[^"\\])*"|[a-zA-Z][a-zA-Z0-9+.-]*://(?:\\.|[^\s"'<>\\])+`)

// authorizationPattern matches an Authorization (or Proxy-Authorization)
// header or field and its value, keeping an auth scheme word such as Bearer
// in the first group so only the credential is replaced.
var authorizationPattern = regexp.MustCompile(`(?i)(\b(?:proxy-)?authorization["']?\s*[:=]\s*["']?(?:(?:bearer|basic|token)\s+)?)[^\s"',;}\]]+`)

// authSchemePattern matches a Bearer or Basic credential outside a header,
// as in "Bad credentials: Bearer ghp_...".
var authSchemePattern = regexp.MustCompile(`(?i)\b((?:bearer|basic)\s+)([A-Za-z0-9._~+/=-]+)`)

// secretKey is a key name that holds a credential: key, token, password,
// secret, api key, auth, credential, signature, alone or as the last word of
// a longer name (access_token, client_secret, x-api-key).
const secretKey = `(?:[a-z0-9]+[_-])*(?:api[_-]?key|key|token|password|passwd|secret|auth|credentials?|signature)`

// jsonSecretPattern matches a JSON string field with a secret key name.
var jsonSecretPattern = regexp.MustCompile(`(?i)("` + secretKey + `"\s*:\s*")(?:\\.|[^"\\])*"`)

// keyValuePattern matches a key=value pair with a secret key name, as in a
// form body or a query string outside a URL.
var keyValuePattern = regexp.MustCompile(`(?i)(\b` + secretKey + `=)[^\s&"',;}]+`)

// tokenPrefixPattern matches credentials recognizable by their prefix:
// OpenAI and Anthropic keys (sk-), GitHub tokens (ghp_, gho_, ghu_, ghs_,
// ghr_, github_pat_), Slack tokens (xoxb-, xoxp-, ...) and AWS access key IDs.
var tokenPrefixPattern = regexp.MustCompile(`\b(?:sk-[A-Za-z0-9_-]{4,}|gh[pousr]_[A-Za-z0-9_]{4,}|github_pat_[A-Za-z0-9_]{4,}|xox[abeoprs]-[A-Za-z0-9-]{4,}|AKIA[0-9A-Z]{12,})`)

// plainWord matches an ordinary lower-case word, which after "bearer" or
// "basic" is English ("basic authentication", "bearer token"), not a
// credential.
var plainWord = regexp.MustCompile(`^[a-z]+$`)

// Text returns s with credentials removed: userinfo, query string and
// fragment from URLs of any scheme (scheme, host and path are kept);
// Authorization header values; Bearer and Basic credentials; values of
// key=value pairs and JSON fields whose key names a secret; and tokens with
// a well-known prefix (sk-, ghp_, github_pat_, xoxb-, AKIA, ...).
func Text(s string) string {
	s = urlPattern.ReplaceAllStringFunc(s, func(match string) string {
		if strings.HasPrefix(match, `"`) {
			return `"` + stripURL(match[1:len(match)-1]) + `"`
		}
		return stripURL(match)
	})
	s = authorizationPattern.ReplaceAllString(s, "${1}"+Placeholder)
	s = authSchemePattern.ReplaceAllStringFunc(s, func(match string) string {
		groups := authSchemePattern.FindStringSubmatch(match)
		if plainWord.MatchString(groups[2]) {
			return match
		}
		return groups[1] + Placeholder
	})
	s = jsonSecretPattern.ReplaceAllString(s, "${1}"+Placeholder+`"`)
	s = keyValuePattern.ReplaceAllString(s, "${1}"+Placeholder)
	return tokenPrefixPattern.ReplaceAllString(s, Placeholder)
}

// stripURL drops the userinfo, query string and fragment of one URL matched
// by urlPattern, keeping scheme, host and path.
func stripURL(rawURL string) string {
	authorityStart := strings.Index(rawURL, "://") + len("://")
	rest := rawURL[authorityStart:]
	if i := strings.IndexAny(rest, "?#"); i >= 0 {
		rest = rest[:i]
	}
	authority, path, _ := strings.Cut(rest, "/")
	if i := strings.LastIndex(authority, "@"); i >= 0 {
		authority = authority[i+1:]
	}
	if path != "" {
		path = "/" + path
	}
	// A path segment may start with "@" (/users/@me, /@org/mcp), and
	// url.String() leaves it unescaped. One inside a segment can be a
	// userinfo with a raw "/" in it (https://user/name:token@host/mcp parses
	// as host "user"), so the path is dropped rather than risk keeping the
	// token.
	for segment := range strings.SplitSeq(path, "/") {
		if strings.LastIndex(segment, "@") > 0 {
			path = ""
			break
		}
	}
	return rawURL[:authorityStart] + authority + path
}

// URL returns rawURL without userinfo, query string or fragment, the parts
// operators put credentials in, so it can be shown to an agent or logged. It
// returns "" unless rawURL parses as an absolute http or https URL with a
// host: anything else (a scheme-less "user:token@host/mcp" parses as scheme
// "user" with the token in the opaque part) could still hold a credential.
func URL(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Opaque != "" || u.Host == "" {
		return ""
	}
	u.User = nil
	u.RawQuery = ""
	u.ForceQuery = false
	u.Fragment = ""
	u.RawFragment = ""
	return u.String()
}

// redactedError is an error whose text has been through Text. It unwraps
// only to a context error, never to the original chain.
type redactedError struct {
	text       string
	contextErr error
}

func (e *redactedError) Error() string { return e.text }
func (e *redactedError) Unwrap() error { return e.contextErr }

// Error returns an error whose text is Text(err.Error()). The original chain
// is dropped, since its errors keep the unredacted values (a *url.Error holds
// the full URL) and anything that unwraps to them could print them. The one
// exception is context.DeadlineExceeded and context.Canceled, which callers
// branch on with errors.Is and which hold no values.
func Error(err error) error {
	if err == nil {
		return nil
	}
	redacted := &redactedError{text: Text(err.Error())}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		redacted.contextErr = context.DeadlineExceeded
	case errors.Is(err, context.Canceled):
		redacted.contextErr = context.Canceled
	}
	return redacted
}
