package quota

import (
	"crypto/sha256"
	"encoding/hex"
	"net/url"
	"strings"
)

// NormalizeEndpoint 与 CPA 实例联动使用相同的地址口径，保留端口和路径。
func NormalizeEndpoint(raw string) string {
	trimmed := strings.TrimSpace(raw)
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return strings.ToLower(strings.TrimRight(trimmed, "/"))
	}
	return strings.ToLower(parsed.Scheme) + "://" + strings.ToLower(parsed.Host) + strings.TrimRight(parsed.EscapedPath(), "/")
}

// UsageIDs 以实际发送目标为准，不使用模型内别名。只把摘要交给指标库。
func UsageIDs(baseURL, key string) (endpoint, credential string) {
	base := NormalizeEndpoint(baseURL)
	if base == "" {
		return "", ""
	}
	e := sha256.Sum256([]byte(base))
	if key != "" {
		// Command Code 的用量端点在主机根，/provider 与 /v1 共享同一额度。
		// OpenCode Go 只合并 Go 路径，不能把 Zen 预付费流量算入订阅。
		if u, err := url.Parse(base); err == nil {
			switch u.Hostname() {
			case "api.commandcode.ai":
				base = u.Scheme + "://" + u.Host
			case "opencode.ai":
				if u.Path == "/zen/go" || strings.HasPrefix(u.Path, "/zen/go/") {
					base = u.Scheme + "://" + u.Host + "/zen/go"
				}
			}
		}
		c := sha256.Sum256([]byte(base + "\x00" + key))
		credential = hex.EncodeToString(c[:])
	}
	return hex.EncodeToString(e[:]), credential
}
