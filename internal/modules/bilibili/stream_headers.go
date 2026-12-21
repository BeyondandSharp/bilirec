// SPDX-License-Identifier: GPL-3.0-only

package bilibili

// StreamRequestHeaders returns the HTTP headers needed to fetch a live stream
// outside the resty clients (for example with the ffmpeg or streamlink
// downloaders): User-Agent, Referer and Origin.
//
// Account cookies (SESSDATA, DedeUserID, bili_jct, ...) are intentionally NOT
// included. Stream and CDN requests may redirect to third-party hosts, and
// following such a redirect with the account Cookie header would leak the
// session. This mirrors biliup df441ea: only the main-site API and the danmaku
// token/enter path carry the account cookie; media requests only need the
// referer/user-agent constants below.
//
// The same constants are used by the live resty clients. The method is safe
// on a nil receiver.
func (c *Client) StreamRequestHeaders() map[string]string {
	return map[string]string{
		"User-Agent": liveUserAgent,
		"Referer":    liveReferer,
		"Origin":     liveOrigin,
	}
}
