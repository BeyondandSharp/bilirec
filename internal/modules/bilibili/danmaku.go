package bilibili

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	danmuInfoAPI          = "https://api.live.bilibili.com/xlive/web-room/v1/index/getDanmuInfo"
	defaultDanmakuHost    = "broadcastlv.chat.bilibili.com"
	defaultDanmakuWssPort = 443
)

var (
	// errDanmakuMissingDedeUserID reports a login cookie without a valid
	// DedeUserID. The token request uses liveClient's cookie identity, so a
	// SESSDATA-only cookie would produce a token bound to an unknown uid; refuse
	// to connect instead of silently mixing identities (biliup e3bb8a1).
	errDanmakuMissingDedeUserID = errors.New("登录态 Cookie 缺少有效的 DedeUserID")
	// errDanmakuEmptyToken reports a login-mode getDanmuInfo response without a
	// token. Returning an error lets the danmaku supervisor reconnect instead of
	// degrading to an anonymous connection (biliup dfdcb96).
	errDanmakuEmptyToken = errors.New("登录态获取弹幕 token 为空")
	// errDanmakuInvalidDedeUserID reports a DedeUserID cookie that is not a
	// positive integer (including 0 and overflow).
	errDanmakuInvalidDedeUserID = errors.New("登录态 Cookie 中的 DedeUserID 无效")
	// errDanmakuConflictingDedeUserID reports multiple DedeUserID cookies with
	// different values.
	errDanmakuConflictingDedeUserID = errors.New("登录态 Cookie 中存在冲突的 DedeUserID")
)

// DanmuInfoHost is one candidate danmaku websocket server.
type DanmuInfoHost struct {
	Host    string `json:"host"`
	WssPort int    `json:"wss_port"`
}

// DanmuInfo holds the token and server candidates used to enter the danmaku
// websocket of a live room.
type DanmuInfo struct {
	Token    string
	HostList []DanmuInfoHost
}

type danmuInfoResponse struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    struct {
		Token    string          `json:"token"`
		HostList []DanmuInfoHost `json:"host_list"`
	} `json:"data"`
}

// danmakuIdentity is a coherent snapshot of the identity that liveClient will
// present to getDanmuInfo and that the websocket enter packet should use.
type danmakuIdentity struct {
	// uid is the identity taken from liveClient's DedeUserID cookie (valid
	// positive integer), or the legacy Session.Account.Mid fallback when there
	// is no login cookie at all.
	uid int
	// buvid is the buvid3 from the same liveClient snapshot (falling back to the
	// main client's buvid3 when liveClient has none).
	buvid string
	// hasSessdata reports a non-empty SESSDATA in liveClient's cookies.
	hasSessdata bool
	// hasDedeUserID reports a valid positive DedeUserID cookie in liveClient.
	hasDedeUserID bool
	// hasDedeUserIDCookie reports any DedeUserID cookie in liveClient, even an
	// invalid one (so an invalid cookie is never silently replaced by the
	// session account fallback).
	hasDedeUserIDCookie bool
	// invalidDedeUserID / conflictingDedeUserID mirror biliup's auth_uid checks.
	invalidDedeUserID     bool
	conflictingDedeUserID bool
	// accountMid is Session.Account.Mid (used only for mismatch diagnostics and
	// the no-cookie fallback).
	accountMid int
}

// resolveDanmakuIdentity reads liveClient cookies (and the main client's buvid3
// fallback) under cookieMu, so the websocket identity and the token request are
// based on the same snapshot instead of an asynchronously synced window.
func (c *Client) resolveDanmakuIdentity() danmakuIdentity {
	c.cookieMu.Lock()
	var liveCookies, mainCookies []*http.Cookie
	if c.liveClient != nil {
		liveCookies = append([]*http.Cookie(nil), c.liveClient.Cookies...)
	}
	if c.Client != nil && c.Resty() != nil {
		mainCookies = append([]*http.Cookie(nil), c.GetCookies()...)
	}
	c.cookieMu.Unlock()

	ident := danmakuIdentity{}
	if acc := c.GetSession().Account; acc != nil {
		ident.accountMid = acc.Mid
	}

	for _, cookie := range liveCookies {
		if cookie == nil {
			continue
		}
		switch cookie.Name {
		case "SESSDATA":
			if strings.TrimSpace(cookie.Value) != "" {
				ident.hasSessdata = true
			}
		case "DedeUserID":
			ident.hasDedeUserIDCookie = true
			uid, err := strconv.Atoi(strings.TrimSpace(cookie.Value))
			if err != nil || uid <= 0 {
				ident.invalidDedeUserID = true
				continue
			}
			if ident.hasDedeUserID {
				if ident.uid != uid {
					ident.conflictingDedeUserID = true
				}
				continue
			}
			ident.uid = uid
			ident.hasDedeUserID = true
		case "buvid3":
			if ident.buvid == "" && cookie.Value != "" {
				ident.buvid = cookie.Value
			}
		}
	}
	if ident.buvid == "" {
		for _, cookie := range mainCookies {
			if cookie != nil && cookie.Name == "buvid3" && cookie.Value != "" {
				ident.buvid = cookie.Value
				break
			}
		}
	}

	// Legacy fallback: without any login cookie, keep using the session account
	// mid (anonymous sessions have no account, so uid stays 0). When SESSDATA is
	// present but DedeUserID is missing/invalid we deliberately do NOT fall back:
	// the login cookie is incoherent and GetDanmuInfo refuses it.
	if ident.uid == 0 && !ident.hasSessdata && !ident.hasDedeUserIDCookie && ident.accountMid > 0 {
		ident.uid = ident.accountMid
	}
	return ident
}

// identityError reports an incoherent login cookie identity without echoing any
// cookie values, mirroring biliup's auth_uid validation.
func (ident danmakuIdentity) identityError() error {
	switch {
	case ident.invalidDedeUserID:
		return errDanmakuInvalidDedeUserID
	case ident.conflictingDedeUserID:
		return errDanmakuConflictingDedeUserID
	case ident.hasSessdata && !ident.hasDedeUserID:
		return errDanmakuMissingDedeUserID
	default:
		return nil
	}
}

// maskIdentityID masks an account/session uid for logs ("123456" -> "1****6").
func maskIdentityID(id int) string {
	if id <= 0 {
		return "0"
	}
	digits := strconv.Itoa(id)
	if len(digits) <= 2 {
		return strings.Repeat("*", len(digits))
	}
	return digits[:1] + strings.Repeat("*", len(digits)-2) + digits[len(digits)-1:]
}

// GetDanmuInfo fetches the danmaku websocket token and host list for a room.
// The request is WBI-signed like other live web APIs.
//
// Anonymous mode (no account cookie and uid == 0) keeps the legacy behavior:
// on any failure (including risk-control error codes such as 352) it degrades
// to the default broadcast host with an empty token, which bilibili accepts for
// anonymous-level danmaku access.
//
// In login mode (liveClient carries SESSDATA or a uid is present) failures and
// an empty token are returned as errors instead of degrading to an anonymous
// connection, so the danmaku supervisor reconnects and retries with a fresh
// token. Error messages never include cookie or token values.
func (c *Client) GetDanmuInfo(ctx context.Context, roomID int) (*DanmuInfo, error) {
	c.danmakuOnce.Do(func() {
		c.cookieMu.Lock()
		if c.liveClient != nil {
			ensureBuvid3Cookie(c.liveClient)
		}
		c.cookieMu.Unlock()
	})

	ident := c.resolveDanmakuIdentity()
	if err := ident.identityError(); err != nil {
		return nil, fmt.Errorf("无法获取弹幕信息：%w", err)
	}
	loggedIn := ident.uid != 0 || ident.hasSessdata

	client := c.liveClient.R().SetContext(ctx)
	client.SetQueryParams(map[string]string{
		"id":   fmt.Sprint(roomID),
		"type": "0",
	})
	newQueryParam, err := c.wbi.SignQuery(client.QueryParam, time.Now())
	if err != nil {
		return nil, fmt.Errorf("无法签名 wbi：%v", err)
	}
	client.QueryParam = newQueryParam

	handleFailure := func(cause error) (*DanmuInfo, error) {
		if loggedIn {
			return nil, cause
		}
		return fallbackDanmuInfo(cause)
	}

	resp, err := client.Get(danmuInfoAPI)
	if err != nil {
		return handleFailure(fmt.Errorf("请求 getDanmuInfo 失败：%v", err))
	} else if resp.StatusCode() != http.StatusOK {
		return handleFailure(fmt.Errorf("getDanmuInfo 状态码：%d", resp.StatusCode()))
	}

	var dir danmuInfoResponse
	if err := json.Unmarshal(resp.Body(), &dir); err != nil {
		return handleFailure(fmt.Errorf("解析 getDanmuInfo 响应失败：%v", err))
	} else if dir.Code != 0 {
		return handleFailure(fmt.Errorf("getDanmuInfo 错误码：%d（%s）", dir.Code, dir.Message))
	}

	info := &DanmuInfo{Token: dir.Data.Token, HostList: dir.Data.HostList}
	if info.Token == "" && loggedIn {
		return nil, fmt.Errorf("%w（错误码：%d）", errDanmakuEmptyToken, dir.Code)
	}
	if len(info.HostList) == 0 {
		info.HostList = []DanmuInfoHost{{Host: defaultDanmakuHost, WssPort: defaultDanmakuWssPort}}
	}
	return info, nil
}

func fallbackDanmuInfo(cause error) (*DanmuInfo, error) {
	log.Warnf("getDanmuInfo 失败，降级使用默认弹幕服务器：%v", cause)
	return &DanmuInfo{
		Token:    "",
		HostList: []DanmuInfoHost{{Host: defaultDanmakuHost, WssPort: defaultDanmakuWssPort}},
	}, nil
}

// DanmakuIdentity returns the uid and buvid3 used in the danmaku websocket
// enter packet. Both may be zero/empty in anonymous mode.
//
// The uid comes from liveClient's DedeUserID cookie (the same cookie snapshot
// getDanmuInfo uses), falling back to Session.Account.Mid only when there is no
// login cookie at all. A mismatch between the two is logged (masked) and the
// cookie identity wins. When SESSDATA is present but DedeUserID is missing or
// invalid, the identity is rejected (uid 0) and an error is logged; getDanmuInfo
// returns an error in the same situation.
func (c *Client) DanmakuIdentity() (uid int, buvid string) {
	ident := c.resolveDanmakuIdentity()
	if err := ident.identityError(); err != nil {
		log.Errorf("弹幕身份无效（%v），拒绝以登录态进入弹幕连接", err)
		return 0, ident.buvid
	}
	if ident.uid > 0 && ident.accountMid > 0 && ident.uid != ident.accountMid {
		log.Warnf("弹幕身份不一致：Cookie DedeUserID=%s 与账号 mid=%s 不同，以 Cookie 身份为准",
			maskIdentityID(ident.uid), maskIdentityID(ident.accountMid))
	}
	return ident.uid, ident.buvid
}
