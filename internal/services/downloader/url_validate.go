// SPDX-License-Identifier: GPL-3.0-only

package downloader

import (
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/bilirec/bilirec/utils"
)

// ErrInvalidExternalURL marks a stream URL rejected before any external
// downloader process is spawned. Callers and tests can match it with
// errors.Is.
var ErrInvalidExternalURL = errors.New("外部下载器 URL 无效")

// ValidateExternalURL validates a resolved stream URL before it is passed as a
// command-line argument to an external downloader (ffmpeg or streamlink).
//
// exec does not use a shell, but a poisoned API response could still hand an
// external program a URL that it treats as an option ("-i") or interprets as a
// non-HTTP protocol ("file://", "concat:"). This defense-in-depth check rejects:
//   - the empty string,
//   - a leading '-',
//   - any ASCII whitespace or control character,
//   - a scheme other than http/https (case-insensitive),
//   - a missing host,
//   - URI userinfo (user:pass@host), which would leak credentials into logs
//     and process listings.
//
// Normal query strings, percent encoding, IPv6 literals, explicit ports and
// fragments are allowed. The returned error never contains an unredacted URL.
func ValidateExternalURL(rawURL string) error {
	if rawURL == "" {
		return errors.New("URL 为空")
	}
	if strings.HasPrefix(rawURL, "-") {
		return errors.New("URL 不能以 '-' 开头")
	}
	for i := 0; i < len(rawURL); i++ {
		c := rawURL[i]
		if c <= 0x20 || c == 0x7f {
			return fmt.Errorf("URL 包含 ASCII 空白或控制字符（字节位置 %d）", i)
		}
	}

	parsed, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("URL 无法解析（url=%s）：%s", utils.RedactURL(rawURL), utils.RedactURLsInText(err.Error()))
	}
	if !strings.EqualFold(parsed.Scheme, "http") && !strings.EqualFold(parsed.Scheme, "https") {
		return fmt.Errorf("不支持的 URL 协议 %q（仅允许 http/https，url=%s）", parsed.Scheme, utils.RedactURL(rawURL))
	}
	if parsed.Opaque != "" || parsed.Host == "" || parsed.Hostname() == "" {
		return fmt.Errorf("URL 缺少主机（url=%s）", utils.RedactURL(rawURL))
	}
	if parsed.User != nil {
		return fmt.Errorf("URL 不允许包含 userinfo（url=%s）", utils.RedactURL(rawURL))
	}
	return nil
}

// validateExternalURLForOpen wraps ValidateExternalURL with the downloader name
// and the sentinel error so Open failures are distinguishable from spawn and
// timeout failures.
func validateExternalURLForOpen(name, rawURL string) error {
	if err := ValidateExternalURL(rawURL); err != nil {
		return fmt.Errorf("%s：%w：%v", name, ErrInvalidExternalURL, err)
	}
	return nil
}
