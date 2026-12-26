package proxy

import "net/url"

// 日志属于独立的输出面。即使未开启请求替换，或允许原文发往可信目标，
// 也不应把上游回显的凭据落盘。只要命中就丢弃整段，避免稳定占位符也被关联。
func (c *RequestContext) logReason(text string) string {
	const omitted = "[敏感或过长的上游信息已省略]"
	// 必须先检查再截断，否则截在密钥中间时既无法精确匹配又会泄露前缀。
	if c.redaction == nil || len(text) > 64<<10 {
		return omitted
	}
	scanner, err := c.redaction.log("log")
	if err != nil || scanner.Text(text) != text || scanner.Err() != nil {
		return omitted
	}
	return readableReason(text)
}

// 上游 URL 的 userinfo、签名查询串和自定义路径都有可能携带凭据。
func logOrigin(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	return u.Scheme + "://" + u.Host
}
