package mediaadapter

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode"
)

// MediaItem 是解析出的一个真实媒体结果：要么为原始 HTTP(S) URL（逐字节保留 query），
// 要么为已按真实魔数验证的 Base64 + MIME（不带 data: 前缀）。
type MediaItem struct {
	URL    string
	Base64 string
	MIME   string
}

// IsURL 报告该条目是否为远程 URL（而非内联 Base64）。
func (m MediaItem) IsURL() bool { return m.URL != "" }

func parseUpstreamJSON(body []byte) (map[string]any, *Error) {
	var root map[string]any
	if err := json.Unmarshal(body, &root); err != nil || root == nil {
		return nil, NewError(http.StatusBadGateway, "media_parse_failed", StageMediaParse, "上游响应不是合法的 JSON 对象，无法解析媒体结果")
	}
	if errVal, ok := root["error"]; ok && errVal != nil {
		if errMap, isMap := errVal.(map[string]any); isMap {
			if len(errMap) == 0 {
				// 空对象不作为错误（个别网关固定输出 "error": {} 占位）。
			} else {
				return nil, errorFromUpstreamMap(errMap, root)
			}
		} else if s, isStr := errVal.(string); isStr && strings.TrimSpace(s) != "" {
			return nil, NewError(http.StatusBadGateway, "upstream_generation_failed", StageUpstreamGenerate, "上游生成失败：%s", s)
		}
	}
	return root, nil
}

func errorFromUpstreamMap(errMap map[string]any, root map[string]any) *Error {
	msg, _ := errMap["message"].(string)
	if msg == "" {
		msg, _ = root["detail"].(string)
	}
	status := http.StatusBadGateway
	switch v := errMap["status_code"].(type) {
	case float64:
		if v >= 400 && v < 600 {
			status = int(v)
		}
	}
	if status == http.StatusBadGateway {
		switch v := errMap["code"].(type) {
		case float64:
			if v >= 400 && v < 600 {
				status = int(v)
			}
		}
	}
	if msg == "" {
		msg = "上游返回错误响应"
	}
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return &Error{Status: status, Code: "upstream_auth_failed", Stage: StageUpstreamAuth, Message: SanitizeMessage("供应商鉴权失败：" + msg), UpstreamStatus: status}
	case status == http.StatusTooManyRequests:
		return &Error{Status: status, Code: "upstream_rate_limited", Stage: StageUpstreamRateLimit, Message: SanitizeMessage("上游限流：" + msg), UpstreamStatus: status}
	default:
		return &Error{Status: status, Code: "upstream_generation_failed", Stage: StageUpstreamGenerate, Message: SanitizeMessage("上游生成失败：" + msg), UpstreamStatus: status}
	}
}

// UpstreamHTTPError 把上游非 2xx 的 HTTP 响应折算成脱敏的 *Error。
// 绝不把上游原始 body、HTML 页面或完整签名 URL 原样回显/写日志。
func UpstreamHTTPError(status int, body []byte) *Error {
	msg := ""
	if root, err := parseUpstreamJSONNoErrorCheck(body); err == nil {
		if em, ok := root["error"].(map[string]any); ok {
			msg, _ = em["message"].(string)
			if msg == "" {
				if s, ok := root["error"].(string); ok {
					msg = s
				}
			}
		} else if es, ok := root["error"].(string); ok {
			msg = es
		}
		if msg == "" {
			msg, _ = root["detail"].(string)
		}
		if msg == "" {
			msg, _ = root["message"].(string)
		}
	}
	if msg == "" {
		// 非 JSON 响应体最多取一小段纯文本用于诊断，经 SanitizeMessage 去除 query/凭据。
		text := strings.TrimSpace(string(body))
		if len(text) > 300 {
			text = text[:300]
		}
		msg = text
	}
	if strings.TrimSpace(msg) == "" {
		msg = fmtStatusText(status)
	}
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return &Error{Status: status, Code: "upstream_auth_failed", Stage: StageUpstreamAuth,
			Message: SanitizeMessage("供应商鉴权失败（HTTP " + itoaStatus(status) + "）：" + msg), UpstreamStatus: status, SentUpstream: true}
	case http.StatusTooManyRequests:
		return &Error{Status: status, Code: "upstream_rate_limited", Stage: StageUpstreamRateLimit,
			Message: SanitizeMessage("上游限流（HTTP 429）：" + msg), UpstreamStatus: status, SentUpstream: true}
	}
	outStatus := status
	stage := StageUpstreamGenerate
	code := "upstream_generation_failed"
	if status < 400 {
		outStatus = http.StatusBadGateway
	}
	return &Error{Status: outStatus, Code: code, Stage: stage,
		Message: SanitizeMessage("上游生成请求失败（HTTP " + itoaStatus(status) + "）：" + msg), UpstreamStatus: status, SentUpstream: true}
}

func parseUpstreamJSONNoErrorCheck(body []byte) (map[string]any, error) {
	var root map[string]any
	err := json.Unmarshal(body, &root)
	return root, err
}

func fmtStatusText(status int) string {
	return "上游 HTTP " + itoaStatus(status) + " " + http.StatusText(status)
}

func itoaStatus(status int) string {
	return strconv.Itoa(status)
}

func validHTTPMediaURL(raw string) bool {
	if raw == "" || strings.ContainsAny(raw, "\r\n\t ") {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
		return false
	}
	return strings.IndexFunc(raw, unicode.IsControl) == -1
}

func hasImageExt(path string) bool {
	p := strings.ToLower(path)
	for _, ext := range []string{".png", ".jpg", ".jpeg", ".webp", ".gif"} {
		if strings.HasSuffix(p, ext) {
			return true
		}
	}
	return false
}

func hasVideoExt(path string) bool {
	p := strings.ToLower(path)
	for _, ext := range []string{".mp4", ".webm", ".mov", ".m4v", ".mkv"} {
		if strings.HasSuffix(p, ext) {
			return true
		}
	}
	return false
}

// looksLikeStandaloneImageURL 判断不在 Markdown/结构化字段里的裸 URL 是否足够像图片地址。
func looksLikeStandaloneImageURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	if hasImageExt(u.Path) {
		return true
	}
	p := strings.ToLower(u.Path)
	if strings.Contains(p, "/images/") || strings.Contains(p, "/image/") {
		return true
	}
	q := strings.ToLower(u.RawQuery)
	return strings.Contains(q, "format=png") || strings.Contains(q, "format=jpeg") || strings.Contains(q, "format=jpg") || strings.Contains(q, "format=webp")
}

func looksLikeStandaloneVideoURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	if hasVideoExt(u.Path) {
		return true
	}
	return strings.Contains(strings.ToLower(u.Path), "/video")
}
