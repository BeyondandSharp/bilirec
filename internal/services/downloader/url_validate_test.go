// SPDX-License-Identifier: GPL-3.0-only

package downloader

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bilirec/bilirec/pkg/logger"
)

func TestValidateExternalURL(t *testing.T) {
	allowed := []struct {
		name string
		url  string
	}{
		{name: "http", url: "http://cdn.example/live/abc.flv"},
		{name: "https", url: "https://cdn.example/live/abc.flv"},
		{name: "uppercase scheme and host", url: "HTTPS://CDN.EXAMPLE/live/abc.flv"},
		{name: "signed query", url: "https://cdn.example/live/abc.flv?wsSecret=sig&sk=tok&expires=1"},
		{name: "percent encoding", url: "https://cdn.example/a%20b/c.flv?x=%2F%3D"},
		{name: "ipv6 and port", url: "https://[2001:db8::1]:8443/live/abc.flv"},
		{name: "explicit port", url: "http://cdn.example:8080/live/abc.flv"},
		{name: "fragment", url: "https://cdn.example/live/abc.flv?sk=1#fragment"},
		{name: "path without extension", url: "https://cdn.example/live/stream"},
	}
	for _, tt := range allowed {
		t.Run("allow/"+tt.name, func(t *testing.T) {
			if err := ValidateExternalURL(tt.url); err != nil {
				t.Fatalf("ValidateExternalURL(%q) = %v, want nil", tt.url, err)
			}
		})
	}

	rejected := []struct {
		name string
		url  string
	}{
		{name: "empty", url: ""},
		{name: "whitespace only", url: "   "},
		{name: "leading dash", url: "-https://cdn.example/live.flv"},
		{name: "leading dash option", url: "-i https://cdn.example/live.flv"},
		{name: "trailing newline", url: "https://cdn.example/live.flv\n"},
		{name: "carriage return injection", url: "https://cdn.example/live.flv\r\nX-Injected: 1"},
		{name: "tab", url: "https://cdn.example/live\t.flv"},
		{name: "interior space", url: "https://cdn.example/live file.flv"},
		{name: "leading space", url: " https://cdn.example/live.flv"},
		{name: "nul byte", url: "https://cdn.example/live.flv\x00"},
		{name: "nul prefix", url: "\x00https://cdn.example/live.flv"},
		{name: "del char", url: "https://cdn.example/live.flv\x7f"},
		{name: "file scheme", url: "file:///etc/passwd"},
		{name: "concat scheme", url: "concat:https://a.example/1.flv|https://b.example/2.flv"},
		{name: "rtmp scheme", url: "rtmp://cdn.example/live"},
		{name: "ftp scheme", url: "ftp://cdn.example/live.flv"},
		{name: "javascript scheme", url: "javascript:alert(1)"},
		{name: "streamlink prefix", url: "httpstream://https://cdn.example/live.flv"},
		{name: "userinfo password", url: "http://user:pass@cdn.example/live.flv"},
		{name: "userinfo username", url: "https://user@cdn.example/live.flv"},
		{name: "invalid port", url: "https://cdn.example:bad/live.flv"},
		{name: "missing host triple slash", url: "https:///no-host"},
		{name: "missing host empty", url: "http://"},
		{name: "missing host empty port", url: "https://:8443/live.flv"},
		{name: "no scheme", url: "cdn.example/live.flv"},
		{name: "protocol relative", url: "//cdn.example/live.flv"},
		{name: "opaque http", url: "http:cdn.example/live.flv"},
		{name: "unterminated ipv6", url: "https://[::1/live.flv"},
	}
	for _, tt := range rejected {
		t.Run("reject/"+tt.name, func(t *testing.T) {
			err := ValidateExternalURL(tt.url)
			if err == nil {
				t.Fatalf("ValidateExternalURL(%q) = nil, want error", tt.url)
			}
		})
	}
}

func TestValidateExternalURLErrorRedactsSecrets(t *testing.T) {
	tests := []struct {
		name   string
		url    string
		secret []string
	}{
		{
			name:   "userinfo rejected",
			url:    "http://user:pass@cdn.example/live.flv?wsSecret=TOPSECRET&sk=SESSION",
			secret: []string{"TOPSECRET", "SESSION", "pass"},
		},
		{
			name:   "parse error with query token",
			url:    "https://[::1/live.flv?wsSecret=TOPSECRET",
			secret: []string{"TOPSECRET"},
		},
		{
			name:   "scheme error with query token",
			url:    "file:///etc/passwd?wsSecret=TOPSECRET",
			secret: []string{"TOPSECRET"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateExternalURL(tt.url)
			if err == nil {
				t.Fatalf("ValidateExternalURL(%q) = nil, want error", tt.url)
			}
			for _, secret := range tt.secret {
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("ValidateExternalURL(%q) error leaked %q: %v", tt.url, secret, err)
				}
			}
		})
	}
}

func TestExternalDownloaderOpenRejectsInvalidURLBeforeSpawn(t *testing.T) {
	invalid := []struct {
		name string
		url  string
	}{
		{name: "local file", url: "file:///etc/passwd"},
		{name: "option injection", url: "-i"},
		{name: "concat protocol", url: "concat:https://a.example/1.flv|https://b.example/2.flv"},
		{name: "userinfo with signed query", url: "https://user:pass@cdn.example/live.flv?wsSecret=TOPSECRET&sk=SESSION"},
		{name: "newline injection", url: "https://cdn.example/live.flv\n"},
		{name: "empty", url: ""},
	}

	for _, tc := range invalid {
		t.Run("ffmpeg/"+tc.name, func(t *testing.T) {
			marker := filepath.Join(t.TempDir(), "spawned")
			fake := writeFakeBin(t, fmt.Sprintf("touch %q", marker))
			d := NewFFmpegDownloader(Options{FFmpegBin: fake, StartTimeout: 200 * time.Millisecond})
			start := time.Now()
			_, err := d.Open(context.Background(), Spec{URL: tc.url, Format: "flv"})
			elapsed := time.Since(start)
			if err == nil {
				t.Fatal("Open must fail for invalid URL")
			}
			if !errors.Is(err, ErrInvalidExternalURL) {
				t.Fatalf("Open error = %v, want ErrInvalidExternalURL", err)
			}
			if errors.Is(err, ErrStartTimeout) || errors.Is(err, ErrNoFirstByte) {
				t.Fatalf("Open reported a process failure instead of validation: %v", err)
			}
			if elapsed > time.Second {
				t.Fatalf("validation took too long: %v", elapsed)
			}
			for _, secret := range []string{"TOPSECRET", "SESSION", ":pass"} {
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("Open error leaked %q: %v", secret, err)
				}
			}
			if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
				t.Fatalf("ffmpeg subprocess must not start for invalid URL (marker stat err=%v)", statErr)
			}
		})

		t.Run("streamlink/"+tc.name, func(t *testing.T) {
			marker := filepath.Join(t.TempDir(), "spawned")
			fake := writeFakeBin(t, fmt.Sprintf("touch %q", marker))
			d := NewStreamlinkDownloader(Options{StreamlinkBin: fake, FFmpegBin: fake, StartTimeout: 200 * time.Millisecond})
			start := time.Now()
			_, err := d.Open(context.Background(), Spec{URL: tc.url, Format: "flv"})
			elapsed := time.Since(start)
			if err == nil {
				t.Fatal("Open must fail for invalid URL")
			}
			if !errors.Is(err, ErrInvalidExternalURL) {
				t.Fatalf("Open error = %v, want ErrInvalidExternalURL", err)
			}
			if errors.Is(err, ErrStartTimeout) || errors.Is(err, ErrNoFirstByte) {
				t.Fatalf("Open reported a process failure instead of validation: %v", err)
			}
			if elapsed > time.Second {
				t.Fatalf("validation took too long: %v", elapsed)
			}
			for _, secret := range []string{"TOPSECRET", "SESSION", ":pass"} {
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("Open error leaked %q: %v", secret, err)
				}
			}
			if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
				t.Fatalf("streamlink subprocess must not start for invalid URL (marker stat err=%v)", statErr)
			}
		})
	}
}

func TestExternalDownloaderOpenRejectsInvalidURLWithMissingBinary(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "does-not-exist")
	invalid := "https://user:pass@cdn.example/live.flv?wsSecret=TOPSECRET"

	t.Run("ffmpeg", func(t *testing.T) {
		d := NewFFmpegDownloader(Options{FFmpegBin: missing, StartTimeout: 100 * time.Millisecond})
		_, err := d.Open(context.Background(), Spec{URL: invalid, Format: "flv"})
		if !errors.Is(err, ErrInvalidExternalURL) {
			t.Fatalf("want ErrInvalidExternalURL, got %v", err)
		}
		if errors.Is(err, ErrStartTimeout) {
			t.Fatalf("must not report start timeout: %v", err)
		}
		if strings.Contains(err.Error(), "TOPSECRET") || strings.Contains(err.Error(), "does-not-exist") {
			t.Fatalf("validation error leaked URL or binary path: %v", err)
		}
	})
	t.Run("streamlink", func(t *testing.T) {
		d := NewStreamlinkDownloader(Options{
			StreamlinkBin: missing,
			FFmpegBin:     missing,
			StartTimeout:  100 * time.Millisecond,
		})
		_, err := d.Open(context.Background(), Spec{URL: invalid, Format: "flv"})
		if !errors.Is(err, ErrInvalidExternalURL) {
			t.Fatalf("want ErrInvalidExternalURL, got %v", err)
		}
		if errors.Is(err, ErrStartTimeout) {
			t.Fatalf("must not report start timeout: %v", err)
		}
		if strings.Contains(err.Error(), "TOPSECRET") || strings.Contains(err.Error(), "does-not-exist") {
			t.Fatalf("validation error leaked URL or binary path: %v", err)
		}
	})
}

func TestExternalDownloaderSpawnErrorRedactsURL(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "does-not-exist")
	signed := "https://cdn.example/live/abc.flv?wsSecret=TOPSECRET&sk=SESSION"

	t.Run("ffmpeg", func(t *testing.T) {
		d := NewFFmpegDownloader(Options{FFmpegBin: missing, StartTimeout: 100 * time.Millisecond})
		_, err := d.Open(context.Background(), Spec{URL: signed, Format: "flv"})
		if err == nil {
			t.Fatal("expected missing ffmpeg binary to fail")
		}
		for _, secret := range []string{"TOPSECRET", "SESSION"} {
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("ffmpeg spawn error leaked %q: %v", secret, err)
			}
		}
		if !strings.Contains(err.Error(), "wsSecret=REDACTED") {
			t.Fatalf("ffmpeg spawn error should carry the redacted URL: %v", err)
		}
	})
	t.Run("streamlink", func(t *testing.T) {
		d := NewStreamlinkDownloader(Options{
			StreamlinkBin: missing,
			FFmpegBin:     missing,
			StartTimeout:  100 * time.Millisecond,
		})
		_, err := d.Open(context.Background(), Spec{URL: signed, Format: "flv"})
		if err == nil {
			t.Fatal("expected missing streamlink binary to fail")
		}
		for _, secret := range []string{"TOPSECRET", "SESSION"} {
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("streamlink spawn error leaked %q: %v", secret, err)
			}
		}
		if !strings.Contains(err.Error(), "wsSecret=REDACTED") {
			t.Fatalf("streamlink spawn error should carry the redacted URL: %v", err)
		}
	})
}

func TestStreamlinkArgsDashSeparator(t *testing.T) {
	spec := Spec{
		URL:    "https://cdn.example/live/abc.flv?wsSecret=sig&sk=tok",
		Format: "flv",
		Headers: map[string]string{
			"Cookie":     "SESSDATA=abc",
			"User-Agent": "UA/1.0",
		},
	}
	args := streamlinkArgs(spec)
	assertStreamlinkTail(t, args, "httpstream://https://cdn.example/live/abc.flv?wsSecret=sig&sk=tok")

	dash := -1
	for i, arg := range args {
		if arg == "--" {
			dash = i
			break
		}
	}
	if dash < 0 {
		t.Fatalf("missing -- separator: %v", args)
	}
	afterDash := args[dash+1:]
	for _, arg := range afterDash {
		if strings.HasPrefix(arg, "-") {
			t.Fatalf("option-like argument after -- would be positional: %v", args)
		}
	}
	// Header options must stay before the separator.
	for i, arg := range args[:dash] {
		if arg == "--http-header" {
			if i+1 >= dash {
				t.Fatalf("--http-header without value before --: %v", args)
			}
		}
	}
}

func TestLineWriterRedactsSignedStreamURLs(t *testing.T) {
	var buf bytes.Buffer
	logger.SetOutput(&buf)
	t.Cleanup(func() { logger.SetOutput(os.Stderr) })

	w := newLineWriter("ffmpeg", logger.Named("test"))
	if _, err := w.Write([]byte("Failed to open https://cdn.example/live/abc.flv?wsSecret=TOPSECRET&sk=SESSION: error 403\n")); err != nil {
		t.Fatal(err)
	}
	w.flush()

	out := buf.String()
	for _, secret := range []string{"TOPSECRET", "SESSION"} {
		if strings.Contains(out, secret) {
			t.Fatalf("lineWriter leaked %q in log: %q", secret, out)
		}
	}
	if !strings.Contains(out, "https://cdn.example/live/abc.flv?wsSecret=REDACTED&sk=REDACTED") {
		t.Fatalf("lineWriter did not keep redacted URL for troubleshooting: %q", out)
	}
}
