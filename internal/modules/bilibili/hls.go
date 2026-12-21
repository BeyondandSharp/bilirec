package bilibili

import (
	"time"

	"github.com/go-resty/resty/v2"
)

// GetLiveHlsPlaylistClient returns a lazy-initialized client for fetching m3u8 playlists.
// Uses a moderate timeout (5s) for mobile-network resilience.
// The client is cached and reused for connection keep-alive.
//
// The client intentionally carries no cookies: HLS playlist requests go to
// stream CDNs and may redirect to other hosts, so account cookies must never be
// attached (biliup df441ea). The request still sends the Referer/User-Agent
// headers configured by configureLiveClient.
func (c *Client) GetLiveHlsPlaylistClient() *resty.Client {
	c.hlsPlaylistClientOnce.Do(func() {
		c.liveHlsPlaylistClient = configureLiveClient(
			resty.New().
				SetRedirectPolicy(resty.FlexibleRedirectPolicy(10)).
				SetTimeout(5*time.Second),
			"application/vnd.apple.mpegurl, application/x-mpegURL, */*",
		)
	})
	return c.liveHlsPlaylistClient
}

// GetLiveHlsSegmentClient returns a lazy-initialized client for fetching segments and maps.
// Uses a longer timeout (20s) to accommodate segment download latency.
// The client is cached and reused for connection keep-alive.
//
// Like the playlist client it is cookie-free; see GetLiveHlsPlaylistClient.
func (c *Client) GetLiveHlsSegmentClient() *resty.Client {
	c.hlsSegmentClientOnce.Do(func() {
		c.liveHlsSegmentClient = configureLiveClient(
			resty.New().
				SetRedirectPolicy(resty.FlexibleRedirectPolicy(10)).
				SetTimeout(20*time.Second),
			"*/*",
		)
	})
	return c.liveHlsSegmentClient
}
