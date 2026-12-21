package bilibili

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"time"

	bili "github.com/CuteReimu/bilibili/v2"
	"github.com/go-resty/resty/v2"
)

var (
	ErrNotControllerMode     = errors.New("后端没有启用 controller 模式")
	ErrQRCodeLoginInProgress = errors.New("已有进行中的二维码登录")
	ErrLoginInProgress       = errors.New("哔哩哔哩登录进行中，无法退出")
	ErrLogoutInProgress      = errors.New("哔哩哔哩正在退出，请稍后再登录")
	ErrAnonymousMode         = errors.New("匿名模式无法退出哔哩哔哩登录")
)

const (
	authStageStartupAccountInfo = "startup_account_info"
	authStageCookieRefresh      = "cookie_refresh"
)

// authOp is the single auth slot a Client holds at a time.
// Login and logout both claim it, so the two can never run concurrently.
type authOp uint32

const (
	authOpNone authOp = iota
	authOpLogin
	authOpLogout
)

func (c *Client) refreshCookiesIfRequired() error {
	_, err, _ := c.refreshSF.Do("bilibili_refresh_cookies", func() (any, error) {
		epoch := c.credEpoch.Load()

		info, err := c.GetWebCookieRefreshInfo()
		if err != nil {
			return nil, fmt.Errorf("获取 cookie 刷新信息失败：%v", err)
		}
		if !info.Refresh {
			log.Debug("Cookie 无需刷新")
			return nil, nil
		}
		csrfResult, err := c.GetWebCookieRefreshCsrf(bili.GetWebCookieRefreshCsrfParam{
			Timestamp: info.Timestamp,
		})
		if err != nil {
			return nil, fmt.Errorf("获取 cookie 刷新 csrf 失败：%v", err)
		}
		refreshed, err := c.RefreshCookie(bili.RefreshCookieParam{
			RefreshToken: c.currentRefreshToken(),
			RefreshCsrf:  csrfResult.RefreshCsrf,
		})
		if err != nil {
			return nil, fmt.Errorf("刷新 cookie 失败：%v", err)
		}
		log.Info("Cookie 刷新成功")
		return nil, c.commitRefresh(epoch, refreshed.RefreshToken)
	})
	if err != nil {
		c.reportAuthFailure(authStageCookieRefresh, "刷新 Cookie 失败", err)
	}
	return err
}

// commitRefresh persists refreshed credentials unless a logout bumped the epoch mid-flight.
func (c *Client) commitRefresh(epoch uint64, refreshToken string) error {
	c.credMu.Lock()
	defer c.credMu.Unlock()
	if c.credEpoch.Load() != epoch {
		c.stripAuthCookies()
		return nil
	}
	if err := c.persistRefreshToken(refreshToken); err != nil {
		return err
	}
	if err := c.writerCookiesToFile(); err != nil {
		return err
	}
	c.syncCookies()
	return nil
}

func (c *Client) writerCookiesToFile() error {
	cookieStr := c.GetCookiesString()
	if err := os.WriteFile(c.cookiePath, []byte(cookieStr), 0600); err != nil {
		return fmt.Errorf("写入 cookie 文件失败：%v", err)
	}
	return nil
}

func (c *Client) writeRefreshTokenToFile(refreshToken string) error {
	c.credMu.Lock()
	defer c.credMu.Unlock()
	return c.persistRefreshToken(refreshToken)
}

// persistRefreshToken updates the in-memory token and its file; the caller must hold credMu.
func (c *Client) persistRefreshToken(refreshToken string) error {
	c.refreshToken = refreshToken
	if err := os.WriteFile(c.refreshTokenPath, []byte(refreshToken), 0600); err != nil {
		return fmt.Errorf("写入 refresh token 文件失败：%v", err)
	}
	return nil
}

// currentRefreshToken reads the token under the credential lock so logout cannot race the refresh.
func (c *Client) currentRefreshToken() string {
	c.credMu.Lock()
	defer c.credMu.Unlock()
	return c.refreshToken
}

func (c *Client) loadOfflineCredentials() (cookie string, refreshToken string, err error) {

	cookieBytes, err := os.ReadFile(c.cookiePath)
	if os.IsNotExist(err) {
		cookie = ""
	} else if err != nil {
		err = fmt.Errorf("读取 cookie 文件失败：%v", err)
	} else {
		cookie = string(cookieBytes)
	}

	refreshTokenBytes, err := os.ReadFile(c.refreshTokenPath)
	if os.IsNotExist(err) {
		refreshToken = ""
	} else if err != nil {
		err = fmt.Errorf("读取 refresh token 文件失败：%v", err)
	} else {
		refreshToken = string(refreshTokenBytes)
	}

	return
}

func (c *Client) refreshCookiesPeriodically(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if err := c.refreshCookiesIfRequired(); err != nil {
				log.Errorf("%v", err)
			}
		case <-ctx.Done():
			return
		}
	}
}

func (c *Client) syncCookies() {
	// Synchronous on purpose: login/Load/refresh complete the liveClient sync
	// before their caller (and its auth slot / credential lock) is released, so
	// a logout can never race a stale background write. Only liveClient (main
	// API + danmaku) receives account cookies; the media clients
	// (liveStreamClient and the HLS playlist/segment clients) must stay
	// cookie-free so redirects to third-party CDNs cannot leak SESSDATA
	// (biliup df441ea).
	c.cookieMu.Lock()
	defer c.cookieMu.Unlock()

	var mainCookies []*http.Cookie
	if c.Client != nil && c.Resty() != nil {
		mainCookies = append([]*http.Cookie(nil), c.GetCookies()...)
	}
	if c.liveClient != nil {
		syncCookieToClient(c.liveClient, mainCookies)
	}
}

// stripAuthCookies keeps only device-identifying cookies and drops login cookies everywhere.
// It is the shared primitive behind logout and a refresh that lands after a logout.
func (c *Client) stripAuthCookies() {
	c.cookieMu.Lock()
	defer c.cookieMu.Unlock()
	c.stripAuthCookiesLocked()
}

// stripAuthCookiesLocked implements stripAuthCookies; the caller must hold cookieMu.
func (c *Client) stripAuthCookiesLocked() {
	var keep []*http.Cookie
	if c.Client != nil && c.Resty() != nil {
		for _, cookie := range c.GetCookies() {
			if cookie.Name == "buvid3" || cookie.Name == "buvid4" {
				keep = append(keep, cookie)
			}
		}
	}

	clone := func() []*http.Cookie {
		return append([]*http.Cookie(nil), keep...)
	}

	if c.Client != nil && c.Resty() != nil {
		c.Resty().Cookies = clone()
	}
	if c.wbi != nil {
		c.wbi.WithCookies(clone())
	}
	// liveClient still talks to the main API and the danmaku server, so it keeps
	// the anonymous device cookies. Media clients hold no cookies at all: they
	// never sync account cookies and logout clears any leftovers.
	if c.liveClient != nil {
		c.liveClient.Cookies = clone()
	}
	for _, client := range []*resty.Client{
		c.liveStreamClient,
		c.liveHlsPlaylistClient,
		c.liveHlsSegmentClient,
	} {
		if client != nil && len(client.Cookies) > 0 {
			client.Cookies = nil
		}
	}
}

// busyErr reports the error a caller should see when someone else already holds the slot.
func (op authOp) busyErr(want authOp) error {
	switch {
	case op == authOpLogin && want == authOpLogout:
		return ErrLoginInProgress
	case op == authOpLogout:
		return ErrLogoutInProgress
	default:
		return ErrQRCodeLoginInProgress
	}
}

func (c *Client) tryBeginAuth(want authOp) error {
	if c.authOp.CompareAndSwap(uint32(authOpNone), uint32(want)) {
		return nil
	}
	return authOp(c.authOp.Load()).busyErr(want)
}

func (c *Client) endAuth(op authOp) {
	c.authOp.CompareAndSwap(uint32(op), uint32(authOpNone))
}

// syncCookieToClient upserts cookies into client. Callers on a Client must hold
// cookieMu (see Client.syncCookies); the package-level function is kept for
// tests and direct use with an otherwise unshared client.
func syncCookieToClient(client *resty.Client, cookies []*http.Cookie) {
	for _, mainCookie := range cookies {
		found := false
		for j, streamCookie := range client.Cookies {
			if mainCookie.Name == streamCookie.Name {
				client.Cookies[j] = mainCookie
				found = true
				break
			}
		}
		if !found {
			client.Cookies = append(client.Cookies, mainCookie)
		}
	}
}
