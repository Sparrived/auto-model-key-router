package proxy

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"
	"sync"
	"time"
)

// 会话复用由客户端显式请求。普通的会话字段、缓存亲和键和工具编号都不是授权依据。
const (
	redactionSessionHeader = "X-AMKR-Redaction-Session"
	maxSessions            = 64
	maxSessionBytes        = 64 << 10
	maxSessionValues       = 256
	sessionLifetime        = 10 * time.Minute
)

var sessionFormat = regexp.MustCompile(`^[A-Za-z0-9_-]{32,128}$`)

func (h *Handler) sessionScope(c *RequestContext, scope string) string {
	if c.Config.LocalAPIKey == "" || h.authorizer != nil {
		return ""
	}
	ids := c.Request.Header.Values(redactionSessionHeader)
	if len(ids) != 1 || !sessionFormat.MatchString(ids[0]) {
		return ""
	}
	// scope 已按鉴权类型、工作空间与访问密钥 ID 分隔；不保留或转发客户端的会话头。
	digest := sha256.Sum256([]byte(scope + "\x00session\x00" + ids[0]))
	return hex.EncodeToString(digest[:])
}

// 只属于一代配置。每个会话从首次写入起固定过期，不因重放而续期。
type redactionSessions struct {
	mu      sync.Mutex
	entries map[string]*sessionValues
}

type sessionValues struct {
	values  map[string]string
	bytes   int
	expires time.Time
	timer   *time.Timer
}

// 复制只读快照，历史值只有在本轮扫描再次遇到对应占位符时才能进入响应。
func (s *redactionSessions) load(key string) map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.entries[key]
	if e == nil || !time.Now().Before(e.expires) {
		return nil
	}
	out := make(map[string]string, len(e.values))
	for k, v := range e.values {
		out[k] = v
	}
	return out
}

func (s *redactionSessions) save(key string, values map[string]string) {
	if len(values) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	e := s.entries[key]
	if e == nil || !now.Before(e.expires) {
		// 清理已过期的条目。全部仍有效时淘汰最早建立的一条，避免持续拒绝新会话。
		var oldest string
		for k, entry := range s.entries {
			if !now.Before(entry.expires) {
				entry.timer.Stop()
				delete(s.entries, k)
			} else if oldest == "" || entry.expires.Before(s.entries[oldest].expires) {
				oldest = k
			}
		}
		if len(s.entries) >= maxSessions {
			s.entries[oldest].timer.Stop()
			delete(s.entries, oldest)
		}
		if s.entries == nil {
			s.entries = make(map[string]*sessionValues)
		}
		e = &sessionValues{values: make(map[string]string), expires: now.Add(sessionLifetime)}
		s.entries[key] = e
		e.timer = time.AfterFunc(sessionLifetime, func() {
			s.mu.Lock()
			// 已被淘汰的旧定时器即使晚到，也不能清理同名的新会话。
			if s.entries[key] == e {
				delete(s.entries, key)
			}
			s.mu.Unlock()
		})
	}
	for tag, value := range values {
		if len(e.values) >= maxSessionValues {
			break
		}
		size := len(tag) + len(value)
		if _, exists := e.values[tag]; exists || size > maxSessionBytes-e.bytes {
			continue
		}
		// 子串可能引用整段对话，不能让短小的秘密把整个请求保留十分钟。
		e.values[tag] = strings.Clone(value)
		e.bytes += size
	}
}
