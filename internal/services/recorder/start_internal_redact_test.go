// SPDX-License-Identifier: GPL-3.0-only

package recorder

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestRedactedURLPreview(t *testing.T) {
	tests := []struct {
		name        string
		raw         string
		mustContain []string
		mustNot     []string
		wantExact   string
	}{
		{
			name:        "signed query redacted",
			raw:         "https://cdn.example/live/abc.flv?wsSecret=TOPSECRET&sk=SESSION&expires=123",
			wantExact:   "https://cdn.example/live/abc.flv?wsSecret=REDACTED&sk=REDACTED&expires=REDACTED",
			mustContain: []string{"cdn.example/live/abc.flv"},
			mustNot:     []string{"TOPSECRET", "SESSION", "123"},
		},
		{
			name:      "no query unchanged",
			raw:       "https://cdn.example/live/abc.flv",
			wantExact: "https://cdn.example/live/abc.flv",
		},
		{
			name:      "fragment redacted",
			raw:       "https://cdn.example/live/abc.flv?sk=SESSION#fragtoken",
			wantExact: "https://cdn.example/live/abc.flv?sk=REDACTED#REDACTED",
			mustNot:   []string{"SESSION", "fragtoken"},
		},
		{
			name:      "empty",
			raw:       "",
			wantExact: "",
		},
		{
			name:        "userinfo redacted",
			raw:         "https://user:pass@cdn.example/live/abc.flv?sk=SESSION",
			wantExact:   "https://REDACTED@cdn.example/live/abc.flv?sk=REDACTED",
			mustContain: []string{"cdn.example/live/abc.flv"},
			mustNot:     []string{"SESSION", "user:pass"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := redactedURLPreview(tt.raw)
			if got != tt.wantExact {
				t.Fatalf("redactedURLPreview(%q) = %q, want %q", tt.raw, got, tt.wantExact)
			}
			for _, want := range tt.mustContain {
				if !strings.Contains(got, want) {
					t.Fatalf("redactedURLPreview(%q) missing %q: %q", tt.raw, want, got)
				}
			}
			for _, secret := range tt.mustNot {
				if strings.Contains(got, secret) {
					t.Fatalf("redactedURLPreview(%q) leaked %q: %q", tt.raw, secret, got)
				}
			}
		})
	}
}

func TestRedactedURLPreviewTruncatesAfterRedaction(t *testing.T) {
	raw := "https://cdn.example/live/" + strings.Repeat("a", 200) + "?wsSecret=TOPSECRET"
	got := redactedURLPreview(raw)
	if len(got) > 160 {
		t.Fatalf("preview len = %d, want <= 160", len(got))
	}
	if len(got) != 160 {
		t.Fatalf("preview len = %d, want 160 (truncated)", len(got))
	}
	if !strings.HasPrefix(got, "https://cdn.example/live/") {
		t.Fatalf("preview lost host/path prefix: %q", got)
	}
	if strings.Contains(got, "TOPSECRET") {
		t.Fatalf("preview leaked secret: %q", got)
	}
}

func TestRedactedErrorText(t *testing.T) {
	if got := redactedErrorText(nil); got != "" {
		t.Fatalf("redactedErrorText(nil) = %q, want empty", got)
	}
	orig := fmt.Errorf(`Get "https://cdn.example/live/abc.flv?wsSecret=TOPSECRET&sk=SESSION": %w`, errors.New("i/o timeout"))
	got := redactedErrorText(orig)
	for _, secret := range []string{"TOPSECRET", "SESSION"} {
		if strings.Contains(got, secret) {
			t.Fatalf("redactedErrorText leaked %q: %q", secret, got)
		}
	}
	if !strings.Contains(got, "https://cdn.example/live/abc.flv?wsSecret=REDACTED&sk=REDACTED") {
		t.Fatalf("redactedErrorText lost host/path or redacted keys: %q", got)
	}
	if !strings.Contains(got, "i/o timeout") {
		t.Fatalf("redactedErrorText lost the non-secret error text: %q", got)
	}
}
