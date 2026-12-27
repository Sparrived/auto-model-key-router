package main

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

const tierReportHeader = "X-Amkr-Codex-Report"

type tierAttempt struct {
	index, policy string
	selected      time.Time
	report        chan string
}

func newTierAttempt(index, policy string) *tierAttempt {
	return &tierAttempt{index: index, policy: policy, selected: time.Now(), report: make(chan string, 1)}
}

func (h *tierHost) tierSlot(trace string) *atomic.Pointer[tierAttempt] {
	v, _ := h.requests.Load(trace)
	slot, _ := v.(*atomic.Pointer[tierAttempt])
	return slot
}

// 响应头可能在 SDK 选定最终账号前就已发出。仅在宿主请求时，随同一响应的尾部回传，
// 不缓冲正文，也不把异步回调绑定到会被 Gin 回收复用的 Context。
func (h *tierHost) observeRequest(c *gin.Context) {
	wanted := c.GetHeader(tierReportHeader) == "1"
	c.Request.Header.Del(tierReportHeader)
	if !wanted || c.Request.Method != http.MethodPost {
		return
	}
	// CPA 的 Gin 日志中间件生成该追踪号，AfterAuth 和 SDK 用量事件均携带同一个值。
	trace := c.GetString("__request_id__")
	if trace == "" {
		return
	}
	var slot atomic.Pointer[tierAttempt]
	if _, exists := h.requests.LoadOrStore(trace, &slot); exists {
		return
	}
	defer h.requests.Delete(trace)
	c.Writer.Header().Add("Trailer", tierReportHeader)
	c.Next()
	attempt := slot.Load()
	if attempt == nil || c.Writer.Status()/100 != 2 {
		return
	}
	// SDK 排队派发用量。只在收尾给它一个很短的调度窗口；超时宁缺勿猜。
	select {
	case report := <-attempt.report:
		c.Header(tierReportHeader, report)
	case <-c.Request.Context().Done():
	case <-time.After(20 * time.Millisecond):
	}
}

func (h *tierHost) HandleUsage(_ context.Context, r usage.Record) {
	if r.Failed || r.Fail.StateOnly || r.Provider != "codex" || r.AuthType != auth.AuthKindOAuth {
		return
	}
	slot := h.tierSlot(r.TraceID)
	if slot == nil {
		return
	}
	a := slot.Load()
	if a == nil || a.index != r.AuthIndex || r.RequestedAt.Before(a.selected) {
		return
	}
	// 只传白名单枚举，不传账号、请求标识或 SDK 原始事件。附加模型的用量不能覆盖主执行。
	report := strings.Join([]string{a.policy, knownTier(r.ServiceTier), knownTier(r.EffectiveServiceTier),
		knownTier(r.ResponseServiceTier, r.Detail.ResponseServiceTier, r.Detail.UpstreamServiceTier)}, ";")
	select {
	case a.report <- report:
	default:
	}
}
