package updatecheck

import (
	"errors"
	"net/url"
	"regexp"
	"strings"
	"unicode"
)

var (
	reURLUserinfo = regexp.MustCompile(`(https?://)[^/@\s]+@`)
	reURLQuery    = regexp.MustCompile(`(https?://[^\s?#'"<>]+)\?[^\s'"<>]*`)
	reBearer      = regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._~+/=-]+`)
	reSecretKV    = regexp.MustCompile(`(?i)\b(api[_-]?key|token|password|secret|sig|signature|proof_key|management_key)(=|:)[^\s,&]+`)
)

// SafeErrorText 生成可写入日志或面板的安全错误摘要：
// 去掉 URL userinfo、query 签名参数与 Bearer/密钥字段，并限制长度（Unicode rune）。
func SafeErrorText(err error, maxRunes int) string {
	if err == nil {
		return ""
	}
	// *url.Error.Error() 会带上完整 URL（可能含跳转后的临时签名 query）。优先取内部原因文本。
	cur := err
	for depth := 0; depth < 8; depth++ {
		var ue *url.Error
		if errors.As(cur, &ue) && ue != nil && ue.Err != nil {
			cur = ue.Err
			continue
		}
		break
	}
	s := strings.TrimSpace(cur.Error())
	s = reURLUserinfo.ReplaceAllString(s, "${1}")
	s = reURLQuery.ReplaceAllString(s, "${1}")
	s = reBearer.ReplaceAllString(s, "Bearer ***")
	s = reSecretKV.ReplaceAllString(s, "${1}${2}***")
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	if maxRunes <= 0 {
		maxRunes = 240
	}
	runes := []rune(s)
	if len(runes) > maxRunes {
		s = string(runes[:maxRunes]) + "…"
	}
	return s
}
