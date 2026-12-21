// SPDX-License-Identifier: GPL-3.0-only

package utils

import (
	"net/url"
	"regexp"
	"strings"
)

// RedactedValue is the placeholder substituted for URL parts that must not be
// written to logs: query values, userinfo, and unparsable query-like suffixes.
const RedactedValue = "REDACTED"

// urlInTextPattern matches absolute and protocol-relative URLs as well as a
// bare query-like fragment (for example inside a wrapped parse error). Query
// fragments require '=' or '&' so ordinary question marks in prose are left
// alone.
var urlInTextPattern = regexp.MustCompile(`(?:[A-Za-z][A-Za-z0-9+.-]*:)?//[^\s"'<>]+|\?[^\s"'<>]*[=&][^\s"'<>]*`)

// RedactURL returns rawURL in a form that is safe to write to logs and error
// messages. The scheme, host and path are preserved so failures can still be
// traced; userinfo is replaced with REDACTED, and each query value is replaced
// with REDACTED while its parameter names are kept (for example
// "https://cdn.example/live.flv?wsSecret=REDACTED&sk=REDACTED"). A non-empty
// fragment is also masked as "#REDACTED" because it can carry tokens on some
// URLs even though it is not sent to the server.
//
// When rawURL cannot be parsed, the conservative fallback keeps only the part
// before the first '?' or '#', masks any userinfo, and replaces the rest with
// "?REDACTED" so query-like secrets cannot leak. Streamlink protocol wrappers
// such as "httpstream://https://..." are preserved and the inner URL is
// redacted recursively.
func RedactURL(rawURL string) string {
	if rawURL == "" {
		return ""
	}
	// Streamlink protocol wrappers (httpstream://https://host/p.flv) keep the
	// wrapper prefix and redact the wrapped URL.
	if idx := strings.Index(rawURL, "://"); idx >= 0 {
		rest := rawURL[idx+3:]
		lower := strings.ToLower(rest)
		if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
			return rawURL[:idx+3] + RedactURL(rest)
		}
	}

	parsed, err := url.Parse(rawURL)
	if err != nil {
		return redactUnparsableURL(rawURL)
	}
	if parsed.User != nil {
		parsed.User = url.User(RedactedValue)
	}
	if parsed.RawQuery != "" {
		parsed.RawQuery = redactQuery(parsed.RawQuery)
	}
	if parsed.Fragment != "" {
		parsed.Fragment = RedactedValue
		parsed.RawFragment = ""
	}
	return parsed.String()
}

// RedactURLsInText redacts every URL found in text. It is meant for error
// strings and log lines that may embed a signed stream URL, for example
// `Get "https://cdn.example/live.flv?wsSecret=...": dial tcp`.
func RedactURLsInText(text string) string {
	if text == "" {
		return text
	}
	return urlInTextPattern.ReplaceAllStringFunc(text, redactURLMatch)
}

// RedactError returns an error whose message has embedded URLs redacted while
// preserving the original error chain for errors.Is/errors.As. A nil error is
// returned unchanged.
func RedactError(err error) error {
	if err == nil {
		return nil
	}
	return &redactedError{err: err, msg: RedactURLsInText(err.Error())}
}

type redactedError struct {
	err error
	msg string
}

func (e *redactedError) Error() string { return e.msg }

func (e *redactedError) Unwrap() error { return e.err }

// redactQuery masks the value of every '&'-separated query parameter while
// keeping parameter names. Parameters without a non-empty name are replaced
// entirely because a bare token in the query must not be mistaken for a name.
func redactQuery(rawQuery string) string {
	if rawQuery == "" {
		return ""
	}
	parts := strings.Split(rawQuery, "&")
	for i, part := range parts {
		if part == "" {
			continue
		}
		if idx := strings.IndexByte(part, '='); idx > 0 {
			parts[i] = part[:idx] + "=" + RedactedValue
		} else {
			parts[i] = RedactedValue
		}
	}
	return strings.Join(parts, "&")
}

// redactUnparsableURL handles strings url.Parse rejected. Everything from the
// first query or fragment delimiter onward is discarded and replaced with a
// fixed marker, and any authority userinfo is masked.
func redactUnparsableURL(raw string) string {
	base := raw
	hadQuery := false
	if idx := strings.IndexAny(raw, "?#"); idx >= 0 {
		base = raw[:idx]
		hadQuery = true
	}
	base = redactUnparsableAuthority(base)
	if hadQuery {
		return base + "?" + RedactedValue
	}
	return base
}

// redactUnparsableAuthority masks the userinfo portion of the authority in a
// string that could not be parsed as a URL.
func redactUnparsableAuthority(raw string) string {
	sep := strings.Index(raw, "://")
	if sep < 0 {
		return raw
	}
	start := sep + 3
	rest := raw[start:]
	authority := rest
	if end := strings.IndexAny(rest, "/?#"); end >= 0 {
		authority = rest[:end]
	}
	at := strings.LastIndexByte(authority, '@')
	if at < 0 {
		return raw
	}
	return raw[:start] + RedactedValue + "@" + rest[at+1:]
}

func redactURLMatch(match string) string {
	urlPart, suffix := splitTrailingPunctuation(match)
	if strings.HasPrefix(urlPart, "?") {
		return "?" + redactQuery(urlPart[1:]) + suffix
	}
	return RedactURL(urlPart) + suffix
}

// splitTrailingPunctuation separates sentence punctuation that the URL pattern
// swallowed from the URL itself. ']' is intentionally not trimmed so an IPv6
// literal like https://[::1] stays intact.
func splitTrailingPunctuation(s string) (string, string) {
	end := len(s)
	for end > 0 {
		switch s[end-1] {
		case '.', ',', ';', ':', '!', '?', ')', '}':
			end--
		default:
			return s[:end], s[end:]
		}
	}
	return "", s
}
