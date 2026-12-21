// SPDX-License-Identifier: GPL-3.0-only

package utils

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
)

func TestRedactURL(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "no query unchanged",
			raw:  "https://cdn.example/live/abc.flv",
			want: "https://cdn.example/live/abc.flv",
		},
		{
			name: "signed query values masked names kept",
			raw:  "https://cdn.example/live/abc.flv?wsSecret=supersecret&sk=session-token&expires=1234567890",
			want: "https://cdn.example/live/abc.flv?wsSecret=REDACTED&sk=REDACTED&expires=REDACTED",
		},
		{
			name: "repeated and encoded query names kept",
			raw:  "https://cdn.example/live/abc.flv?wsSecret=a&wsSecret=b&token=%2F%3D",
			want: "https://cdn.example/live/abc.flv?wsSecret=REDACTED&wsSecret=REDACTED&token=REDACTED",
		},
		{
			name: "bare query token replaced entirely",
			raw:  "https://cdn.example/live/abc.flv?supersecrettoken",
			want: "https://cdn.example/live/abc.flv?REDACTED",
		},
		{
			name: "empty query name replaced entirely",
			raw:  "https://cdn.example/live/abc.flv?=supersecret&sk=abc",
			want: "https://cdn.example/live/abc.flv?REDACTED&sk=REDACTED",
		},
		{
			name: "fragment redacted",
			raw:  "https://cdn.example/live/abc.flv?sk=supersecret#supersecrettoken",
			want: "https://cdn.example/live/abc.flv?sk=REDACTED#REDACTED",
		},
		{
			name: "userinfo masked",
			raw:  "https://user:pass@cdn.example/live/abc.flv?sk=supersecret",
			want: "https://REDACTED@cdn.example/live/abc.flv?sk=REDACTED",
		},
		{
			name: "streamlink httpstream wrapper keeps prefix",
			raw:  "httpstream://https://cdn.example/live/abc.flv?wsSecret=supersecret",
			want: "httpstream://https://cdn.example/live/abc.flv?wsSecret=REDACTED",
		},
		{
			name: "percent encoding preserved",
			raw:  "https://cdn.example/a%20b/c.flv?x=%2F&sk=supersecret",
			want: "https://cdn.example/a%20b/c.flv?x=REDACTED&sk=REDACTED",
		},
		{
			name: "ipv6 host port preserved",
			raw:  "https://[2001:db8::1]:8443/live/abc.flv?sk=supersecret#frag",
			want: "https://[2001:db8::1]:8443/live/abc.flv?sk=REDACTED#REDACTED",
		},
		{
			name: "empty string",
			raw:  "",
			want: "",
		},
		{
			name: "unparsable scheme query masked",
			raw:  "://bad?wsSecret=supersecret",
			want: "://bad?REDACTED",
		},
		{
			name: "unparsable with space and query masked",
			raw:  "http://bad host/live.flv?wsSecret=supersecret",
			want: "http://bad host/live.flv?REDACTED",
		},
		{
			name: "unparsable userinfo and query masked",
			raw:  "http://user:pass@bad host/live.flv?sk=supersecret",
			want: "http://REDACTED@bad host/live.flv?REDACTED",
		},
		{
			name: "unparsable fragment masked",
			raw:  "http://[::1#supersecret",
			want: "http://[::1?REDACTED",
		},
		{
			name: "unparsable without query keeps base",
			raw:  "http://[::1",
			want: "http://[::1",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := RedactURL(tt.raw)
			if got != tt.want {
				t.Fatalf("RedactURL(%q) = %q, want %q", tt.raw, got, tt.want)
			}
			for _, secret := range []string{"supersecret", "session-token", "=pass", ":pass"} {
				if strings.Contains(tt.raw, secret) && strings.Contains(got, secret) {
					t.Fatalf("RedactURL(%q) leaked %q in %q", tt.raw, secret, got)
				}
			}
		})
	}
}

func TestRedactURLsInText(t *testing.T) {
	tests := []struct {
		name        string
		text        string
		want        string
		mustContain []string
		mustNot     []string
	}{
		{
			name:    "no url unchanged",
			text:    "context deadline exceeded",
			want:    "context deadline exceeded",
			mustNot: nil,
		},
		{
			name: "empty text unchanged",
			text: "",
			want: "",
		},
		{
			name:        "resty style error",
			text:        `Get "https://cdn.example/live/abc.flv?wsSecret=SUPERSECRET&sk=SESSION": dial tcp: i/o timeout`,
			want:        `Get "https://cdn.example/live/abc.flv?wsSecret=REDACTED&sk=REDACTED": dial tcp: i/o timeout`,
			mustContain: []string{"cdn.example/live/abc.flv", "wsSecret=REDACTED"},
			mustNot:     []string{"SUPERSECRET", "SESSION"},
		},
		{
			name:    "parse error with token query",
			text:    `parse "https://cdn.example/a.flv?wsSecret=SUPERSECRET%zz": invalid URL escape "%zz"`,
			want:    `parse "https://cdn.example/a.flv?wsSecret=REDACTED": invalid URL escape "%zz"`,
			mustNot: []string{"SUPERSECRET"},
		},
		{
			name:    "schemeless malformed url in error",
			text:    `parse "://bad?sk=SESSION": missing protocol scheme`,
			want:    `parse "://bad?sk=REDACTED": missing protocol scheme`,
			mustNot: []string{"SESSION"},
		},
		{
			name:    "bare query fragment in error",
			text:    "request failed for bad?sk=SESSION&x=1",
			want:    "request failed for bad?sk=REDACTED&x=REDACTED",
			mustNot: []string{"SESSION"},
		},
		{
			name:    "multiple urls",
			text:    "first https://a.example/x?sk=AAA then https://b.example/y?sk=BBB done",
			want:    "first https://a.example/x?sk=REDACTED then https://b.example/y?sk=REDACTED done",
			mustNot: []string{"AAA", "BBB"},
		},
		{
			name:    "trailing punctuation preserved",
			text:    "failed: https://cdn.example/x.flv?sk=SESSION).",
			want:    "failed: https://cdn.example/x.flv?sk=REDACTED).",
			mustNot: []string{"SESSION"},
		},
		{
			name:    "streamlink wrapper",
			text:    "error httpstream://https://cdn.example/a.flv?sk=SESSION: broken pipe",
			want:    "error httpstream://https://cdn.example/a.flv?sk=REDACTED: broken pipe",
			mustNot: []string{"SESSION"},
		},
		{
			name:    "question mark in prose untouched",
			text:    "should we retry? yes",
			want:    "should we retry? yes",
			mustNot: nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := RedactURLsInText(tt.text)
			if got != tt.want {
				t.Fatalf("RedactURLsInText(%q) = %q, want %q", tt.text, got, tt.want)
			}
			for _, want := range tt.mustContain {
				if !strings.Contains(got, want) {
					t.Fatalf("RedactURLsInText(%q) missing %q: %q", tt.text, want, got)
				}
			}
			for _, secret := range tt.mustNot {
				if strings.Contains(got, secret) {
					t.Fatalf("RedactURLsInText(%q) leaked %q: %q", tt.text, secret, got)
				}
			}
		})
	}
}

func TestRedactError(t *testing.T) {
	if got := RedactError(nil); got != nil {
		t.Fatalf("RedactError(nil) = %v, want nil", got)
	}
	sentinel := errors.New("boom")
	orig := fmt.Errorf(`Get "https://cdn.example/live.flv?wsSecret=SUPERSECRET": %w`, sentinel)
	redacted := RedactError(orig)
	if redacted == nil {
		t.Fatal("RedactError returned nil")
	}
	if strings.Contains(redacted.Error(), "SUPERSECRET") {
		t.Fatalf("RedactError leaked secret: %q", redacted.Error())
	}
	if !strings.Contains(redacted.Error(), "wsSecret=REDACTED") {
		t.Fatalf("RedactError did not keep redacted query name: %q", redacted.Error())
	}
	if !errors.Is(redacted, sentinel) {
		t.Fatalf("RedactError broke errors.Is chain: %v", redacted)
	}
	if errors.Unwrap(redacted) != orig {
		t.Fatal("RedactError did not preserve the original error")
	}
	if !errors.Is(orig, sentinel) {
		t.Fatal("original error chain unexpectedly changed")
	}
	// Unrelated errors without URLs keep their text.
	if got := RedactError(io.EOF).Error(); got != io.EOF.Error() {
		t.Fatalf("RedactError(io.EOF) = %q, want %q", got, io.EOF.Error())
	}
}
