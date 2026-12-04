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
	"slices"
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
// form body, a query string outside a URL or a logfmt line. A quoted value
// is matched to its closing quote, spaces included; the opening quote is
// captured (groups 2-4) so the replacement keeps the value's quoting. An
// unquoted value ends at whitespace or a delimiter.
var keyValuePattern = regexp.MustCompile(`(?i)(\b` + secretKey + `=)(?:(")[^"]*"|(')[^']*'|(["']?)[^\s&"',;}]+)`)

// tokenPrefixPattern matches credentials recognizable by their prefix:
// OpenAI and Anthropic keys (sk-), GitHub tokens (ghp_, gho_, ghu_, ghs_,
// ghr_, github_pat_), Slack tokens (xoxb-, xoxp-, ...) and AWS access key IDs.
var tokenPrefixPattern = regexp.MustCompile(`\b(?:sk-[A-Za-z0-9_-]{4,}|gh[pousr]_[A-Za-z0-9_]{4,}|github_pat_[A-Za-z0-9_]{4,}|xox[abeoprs]-[A-Za-z0-9-]{4,}|AKIA[0-9A-Z]{12,})`)

// plainWord matches a short lower-case word, which after "bearer" or
// "basic" is English ("basic authentication", "bearer token"), not a
// credential. Longer all-lower-case strings are treated as credentials.
var plainWord = regexp.MustCompile(`^[a-z]{1,15}$`)

// Text returns s with credentials removed: userinfo, query string and
// fragment from URLs of any scheme (scheme, host and path are kept);
// Authorization header values; Bearer and Basic credentials; values of
// key=value pairs and JSON fields whose key names a secret; and tokens with
// a well-known prefix (sk-, ghp_, github_pat_, xoxb-, AKIA, ...).
func Text(s string) string {
	return Secrets{}.Text(s)
}

// patternText applies the pattern redaction described on Text.
func patternText(s string) string {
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
	s = keyValuePattern.ReplaceAllString(s, "${1}${2}${3}${4}"+Placeholder+"${2}${3}")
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
	return Secrets{}.Error(err)
}

// minSecretLen is the shortest configured value Secrets replaces. Shorter
// values (an api-version such as "2024") are too likely to appear in
// ordinary text, and too short to be a credential.
const minSecretLen = 8

// Secrets removes known secret values, such as a configured API key, from
// text verbatim before the pattern redaction of Text. Patterns can't
// recognize a bare value or one echoed in an unfamiliar form ("api-key:
// <hex>"), but a caller that holds the value can. The zero value removes
// nothing beyond the patterns.
type Secrets struct {
	replacer *strings.Replacer
}

// NewSecrets returns a Secrets that removes each of values. Values shorter
// than minSecretLen are skipped.
func NewSecrets(values ...string) Secrets {
	kept := make([]string, 0, len(values))
	for _, v := range values {
		if len(v) >= minSecretLen {
			kept = append(kept, v)
		}
	}
	if len(kept) == 0 {
		return Secrets{}
	}
	// A Replacer tries its old strings in argument order at each position,
	// so longer values go first: a value that is a prefix of another must not
	// leave the other's tail behind.
	slices.SortFunc(kept, func(a, b string) int { return len(b) - len(a) })
	pairs := make([]string, 0, 2*len(kept))
	for _, v := range kept {
		pairs = append(pairs, v, Placeholder)
	}
	return Secrets{replacer: strings.NewReplacer(pairs...)}
}

// Text returns text with the known values and then the patterns of the
// package-level Text removed.
func (s Secrets) Text(text string) string {
	if s.replacer != nil {
		text = s.replacer.Replace(text)
	}
	return patternText(text)
}

// Error is the package-level Error with the known values also removed.
func (s Secrets) Error(err error) error {
	if err == nil {
		return nil
	}
	redacted := &redactedError{text: s.Text(err.Error())}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		redacted.contextErr = context.DeadlineExceeded
	case errors.Is(err, context.Canceled):
		redacted.contextErr = context.Canceled
	}
	return redacted
}
