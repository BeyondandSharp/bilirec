// SPDX-License-Identifier: GPL-3.0-only

package bilibili

import (
	"strings"
	"testing"

	bili "github.com/CuteReimu/bilibili/v2"
)

func TestStreamRequestHeadersNeverCarryCookies(t *testing.T) {
	client := &Client{Client: bili.New()}
	client.SetCookiesString("SESSDATA=secret-sess; Path=/; Domain=.bilibili.com\nDedeUserID=42; Path=/\nbuvid3=xyz; Path=/")

	headers := client.StreamRequestHeaders()

	if got := headers["User-Agent"]; got != liveUserAgent {
		t.Fatalf("User-Agent = %q, want %q", got, liveUserAgent)
	}
	if got := headers["Referer"]; got != liveReferer {
		t.Fatalf("Referer = %q, want %q", got, liveReferer)
	}
	if got := headers["Origin"]; got != liveOrigin {
		t.Fatalf("Origin = %q, want %q", got, liveOrigin)
	}
	if cookie, ok := headers["Cookie"]; ok {
		t.Fatalf("stream headers must not carry Cookie, got %q", cookie)
	}
	if len(headers) != 3 {
		t.Fatalf("expected only the 3 non-cookie headers, got %v", headers)
	}
	for key, value := range headers {
		if strings.Contains(value, "secret-sess") || strings.Contains(value, "DedeUserID") {
			t.Fatalf("header %q leaked account cookie: %q", key, value)
		}
	}
}

func TestStreamRequestHeadersAfterCookieSyncStillCookieFree(t *testing.T) {
	client := newCookieIsolationClient(t)
	client.syncCookies()

	headers := client.StreamRequestHeaders()
	if _, ok := headers["Cookie"]; ok {
		t.Fatalf("expected no Cookie header after cookie sync, got %q", headers["Cookie"])
	}
	// The main API/danmaku client still has the account cookie; only media
	// request headers are stripped of it.
	if v := findCookieValue(client.liveClient.Cookies, "SESSDATA"); v != "secret-sess" {
		t.Fatalf("liveClient SESSDATA = %q, want account cookie", v)
	}
}

func TestStreamRequestHeadersNilClient(t *testing.T) {
	var client *Client
	headers := client.StreamRequestHeaders()
	if len(headers) != 3 {
		t.Fatalf("expected 3 headers from nil client, got %v", headers)
	}
	if _, ok := headers["Cookie"]; ok {
		t.Fatalf("nil client must not produce Cookie header, got %q", headers["Cookie"])
	}
	if headers["User-Agent"] != liveUserAgent || headers["Referer"] != liveReferer || headers["Origin"] != liveOrigin {
		t.Fatalf("unexpected nil-client headers: %v", headers)
	}
}
