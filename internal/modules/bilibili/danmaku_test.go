package bilibili

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	bili "github.com/CuteReimu/bilibili/v2"
)

func danmuResponseBody(code int, message, token string, hosts []map[string]any) []byte {
	if hosts == nil {
		hosts = []map[string]any{}
	}
	body, err := json.Marshal(map[string]any{
		"code":    code,
		"message": message,
		"data": map[string]any{
			"token":     token,
			"host_list": hosts,
		},
	})
	if err != nil {
		panic(err)
	}
	return body
}

func setLiveClientCookie(client *Client, name, value string) {
	client.liveClient.Cookies = append(client.liveClient.Cookies, &http.Cookie{Name: name, Value: value})
}

func TestDanmakuIdentityPrefersLiveClientCookies(t *testing.T) {
	client := newTestBilibiliClient(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, danmuResponseBody(0, "0", "token", nil))
	})
	client.session.Store(&AuthSession{State: StateAuthenticated, Account: &bili.AccountInformation{Mid: 42}})
	// The main client has a different buvid3; the liveClient snapshot must win.
	client.Resty().Cookies = []*http.Cookie{{Name: "buvid3", Value: "main-buvid"}}
	setLiveClientCookie(client, "SESSDATA", "secret-sess")
	setLiveClientCookie(client, "DedeUserID", "12345")
	setLiveClientCookie(client, "buvid3", "live-buvid")

	uid, buvid := client.DanmakuIdentity()
	if uid != 12345 {
		t.Fatalf("uid = %d, want cookie DedeUserID 12345", uid)
	}
	if buvid != "live-buvid" {
		t.Fatalf("buvid = %q, want %q", buvid, "live-buvid")
	}
}

func TestDanmakuIdentityAnonymous(t *testing.T) {
	client := newTestBilibiliClient(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, danmuResponseBody(0, "0", "", nil))
	})

	uid, buvid := client.DanmakuIdentity()
	if uid != 0 {
		t.Fatalf("anonymous uid = %d, want 0", uid)
	}
	if buvid != "" {
		t.Fatalf("anonymous buvid = %q, want empty", buvid)
	}
}

func TestDanmakuIdentityMissingDedeUserID(t *testing.T) {
	client := newTestBilibiliClient(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, danmuResponseBody(0, "0", "token", nil))
	})
	client.session.Store(&AuthSession{State: StateAuthenticated, Account: &bili.AccountInformation{Mid: 42}})
	setLiveClientCookie(client, "SESSDATA", "secret-sess")
	setLiveClientCookie(client, "buvid3", "buvid-x")

	uid, buvid := client.DanmakuIdentity()
	if uid != 0 {
		t.Fatalf("SESSDATA without DedeUserID must not fall back to account mid, got uid %d", uid)
	}
	if buvid != "buvid-x" {
		t.Fatalf("buvid = %q, want %q", buvid, "buvid-x")
	}
}

func TestDanmakuIdentityAccountFallbackWithoutLoginCookie(t *testing.T) {
	client := newTestBilibiliClient(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, danmuResponseBody(0, "0", "token", nil))
	})
	client.session.Store(&AuthSession{State: StateAuthenticated, Account: &bili.AccountInformation{Mid: 42}})

	uid, buvid := client.DanmakuIdentity()
	if uid != 42 {
		t.Fatalf("uid = %d, want legacy account fallback 42", uid)
	}
	if buvid != "" {
		t.Fatalf("buvid = %q, want empty", buvid)
	}
}

func TestDanmakuIdentityBuvid3FallsBackToMainClient(t *testing.T) {
	client := newTestBilibiliClient(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, danmuResponseBody(0, "0", "token", nil))
	})
	client.Resty().Cookies = []*http.Cookie{{Name: "buvid3", Value: "main-buvid"}}

	uid, buvid := client.DanmakuIdentity()
	if uid != 0 {
		t.Fatalf("uid = %d, want 0", uid)
	}
	if buvid != "main-buvid" {
		t.Fatalf("buvid = %q, want main client fallback %q", buvid, "main-buvid")
	}
}

func TestDanmakuIdentityRejectsInvalidDedeUserID(t *testing.T) {
	tests := []struct {
		name    string
		cookies []*http.Cookie
	}{
		{
			name:    "non-numeric",
			cookies: []*http.Cookie{{Name: "DedeUserID", Value: "INVALID_FIXTURE"}},
		},
		{
			name:    "zero",
			cookies: []*http.Cookie{{Name: "DedeUserID", Value: "0"}},
		},
		{
			name: "conflicting values",
			cookies: []*http.Cookie{
				{Name: "DedeUserID", Value: "12345"},
				{Name: "DedeUserID", Value: "67890"},
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := newTestAPIServer(t, func(w http.ResponseWriter, r *http.Request) {
				writeJSON(w, danmuResponseBody(0, "0", "token", nil))
			})
			client := newTestBilibiliClient(t, server.Server.Config.Handler.ServeHTTP)
			client.session.Store(&AuthSession{State: StateAuthenticated, Account: &bili.AccountInformation{Mid: 42}})
			client.liveClient.Cookies = append(client.liveClient.Cookies, test.cookies...)

			uid, _ := client.DanmakuIdentity()
			if uid != 0 {
				t.Fatalf("invalid DedeUserID must not produce a uid, got %d", uid)
			}
			info, err := client.GetDanmuInfo(context.Background(), 1)
			if err == nil || info != nil {
				t.Fatalf("expected identity error, got info=%+v err=%v", info, err)
			}
			if server.requestCount() != 0 {
				t.Fatalf("identity error must not send getDanmuInfo, got %d requests", server.requestCount())
			}
			for _, secret := range []string{"INVALID_FIXTURE", "12345", "67890"} {
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("error leaked %q: %v", secret, err)
				}
			}
		})
	}
}

func TestGetDanmuInfoRejectsSessdataWithoutDedeUserID(t *testing.T) {
	server := newTestAPIServer(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, danmuResponseBody(0, "0", "token", nil))
	})
	client := newTestBilibiliClient(t, server.Server.Config.Handler.ServeHTTP)
	setLiveClientCookie(client, "SESSDATA", "secret-sess")

	info, err := client.GetDanmuInfo(context.Background(), 1)
	if !errors.Is(err, errDanmakuMissingDedeUserID) {
		t.Fatalf("expected errDanmakuMissingDedeUserID, got info=%+v err=%v", info, err)
	}
	if info != nil {
		t.Fatalf("expected nil info on identity error, got %+v", info)
	}
	if server.requestCount() != 0 {
		t.Fatalf("identity error must not send getDanmuInfo, got %d requests", server.requestCount())
	}
	if strings.Contains(err.Error(), "secret-sess") {
		t.Fatalf("error leaked cookie value: %v", err)
	}
}

func TestGetDanmuInfoLoginModeDoesNotFallBackToAnonymous(t *testing.T) {
	tests := []struct {
		name    string
		handler http.HandlerFunc
		wantErr error
	}{
		{
			name: "success response without token",
			handler: func(w http.ResponseWriter, r *http.Request) {
				writeJSON(w, danmuResponseBody(0, "0", "", []map[string]any{
					{"host": "host.example.com", "wss_port": 443},
				}))
			},
			wantErr: errDanmakuEmptyToken,
		},
		{
			name: "risk control error code",
			handler: func(w http.ResponseWriter, r *http.Request) {
				writeJSON(w, danmuResponseBody(352, "risk control", "", nil))
			},
		},
		{
			name: "http error status",
			handler: func(w http.ResponseWriter, r *http.Request) {
				http.Error(w, "boom", http.StatusInternalServerError)
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := newTestAPIServer(t, test.handler)
			client := newTestBilibiliClient(t, server.Server.Config.Handler.ServeHTTP)
			setLiveClientCookie(client, "SESSDATA", "secret-sess")
			setLiveClientCookie(client, "DedeUserID", "12345")
			setLiveClientCookie(client, "buvid3", "secret-buvid")

			info, err := client.GetDanmuInfo(context.Background(), 1)
			if err == nil {
				t.Fatalf("login mode must return an error, got info=%+v", info)
			}
			if test.wantErr != nil && !errors.Is(err, test.wantErr) {
				t.Fatalf("err = %v, want errors.Is(%v)", err, test.wantErr)
			}
			if info != nil {
				t.Fatalf("expected nil info on error, got %+v", info)
			}
			if server.requestCount() != 1 {
				t.Fatalf("expected 1 request, got %d", server.requestCount())
			}
			msg := err.Error()
			for _, secret := range []string{"secret-sess", "secret-buvid", "DedeUserID=12345"} {
				if strings.Contains(msg, secret) {
					t.Fatalf("error leaked %q: %v", secret, msg)
				}
			}
		})
	}
}

func TestGetDanmuInfoLoginModeSuccess(t *testing.T) {
	server := newTestAPIServer(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, danmuResponseBody(0, "0", "login-token", []map[string]any{
			{"host": "host.example.com", "wss_port": 443},
		}))
	})
	client := newTestBilibiliClient(t, server.Server.Config.Handler.ServeHTTP)
	setLiveClientCookie(client, "SESSDATA", "secret-sess")
	setLiveClientCookie(client, "DedeUserID", "12345")
	setLiveClientCookie(client, "buvid3", "secret-buvid")

	info, err := client.GetDanmuInfo(context.Background(), 1)
	if err != nil {
		t.Fatalf("GetDanmuInfo: %v", err)
	}
	if info.Token != "login-token" {
		t.Fatalf("token = %q, want %q", info.Token, "login-token")
	}
	if len(info.HostList) != 1 || info.HostList[0].Host != "host.example.com" {
		t.Fatalf("host list = %+v", info.HostList)
	}
	if cookie := server.headerAt(0).Get("Cookie"); !strings.Contains(cookie, "SESSDATA=secret-sess") {
		t.Fatalf("login token request should carry liveClient cookie, got %q", cookie)
	}
}

func TestGetDanmuInfoAnonymousKeepsFallback(t *testing.T) {
	t.Run("risk control error degrades to default host", func(t *testing.T) {
		server := newTestAPIServer(t, func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, danmuResponseBody(352, "risk control", "", nil))
		})
		client := newTestBilibiliClient(t, server.Server.Config.Handler.ServeHTTP)

		info, err := client.GetDanmuInfo(context.Background(), 1)
		if err != nil {
			t.Fatalf("anonymous mode must keep fallback, got error: %v", err)
		}
		if info.Token != "" {
			t.Fatalf("fallback token = %q, want empty", info.Token)
		}
		if len(info.HostList) != 1 || info.HostList[0].Host != defaultDanmakuHost || info.HostList[0].WssPort != defaultDanmakuWssPort {
			t.Fatalf("fallback host list = %+v", info.HostList)
		}
	})

	t.Run("success without token keeps default host degradation", func(t *testing.T) {
		server := newTestAPIServer(t, func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, danmuResponseBody(0, "0", "", nil))
		})
		client := newTestBilibiliClient(t, server.Server.Config.Handler.ServeHTTP)

		info, err := client.GetDanmuInfo(context.Background(), 1)
		if err != nil {
			t.Fatalf("anonymous mode must keep degradation, got error: %v", err)
		}
		if info.Token != "" {
			t.Fatalf("token = %q, want empty", info.Token)
		}
		if len(info.HostList) != 1 || info.HostList[0].Host != defaultDanmakuHost {
			t.Fatalf("host list = %+v", info.HostList)
		}
	})

	t.Run("anonymous success keeps token and hosts", func(t *testing.T) {
		server := newTestAPIServer(t, func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, danmuResponseBody(0, "0", "anon-token", []map[string]any{
				{"host": "anon.example.com", "wss_port": 443},
			}))
		})
		client := newTestBilibiliClient(t, server.Server.Config.Handler.ServeHTTP)

		info, err := client.GetDanmuInfo(context.Background(), 1)
		if err != nil {
			t.Fatalf("GetDanmuInfo: %v", err)
		}
		if info.Token != "anon-token" || len(info.HostList) != 1 || info.HostList[0].Host != "anon.example.com" {
			t.Fatalf("unexpected info: %+v", info)
		}
	})
}
