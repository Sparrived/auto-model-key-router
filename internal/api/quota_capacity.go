package api

import (
	"context"
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/Sparrived/auto-model-key-router/internal/metrics"
	"github.com/Sparrived/auto-model-key-router/internal/pricing"
)

// 单账号可按端点归集；开启队列后只用该账号连续覆盖的执行记录。
type quotaScope struct {
	endpoint, credential, account string
	since, until                  int64
	minutes                       int
	windowKey                     string
	models                        map[string]cpaModelQuota
}

func capacityMinutes(w cpaQuotaWindow) int {
	if w.WindowMinutes > 0 {
		return w.WindowMinutes
	}
	switch strings.ToLower(w.Window) {
	case "5h":
		return 300
	case "24h", "daily", "1d":
		return 1440
	case "weekly", "7d":
		return 10080
	case "monthly", "30d":
		return 43200
	}
	return 0
}

// 账号窗口按限额池聚合，而非按模型拆分。模型明细用于排除其它时长的用量，
// 尤其不能把生图的 24 小时 primary 算进文本 5 小时 primary 或其周窗口。
func (s quotaScope) filterRows(rows []metrics.QuotaRequest) ([]metrics.QuotaRequest, bool) {
	if !strings.HasPrefix(s.windowKey, "codex/") {
		return rows, true
	}
	matched := rows[:0]
	for _, r := range rows {
		image := r.ImageRequest || r.ImageCount != nil
		if !image && !validCapacityRequest(r) {
			// 失败通常不附额度头；留给后续按时间切段，不能阻断整段历史。
			matched = append(matched, r)
			continue
		}
		matches, known := s.modelPool(r.Model)
		if !known || (image && matches) {
			return nil, false
		}
		if matches {
			matched = append(matched, r)
		}
	}
	return matched, true
}

// 同一窗口位置可能对应多个时长，只有显式无效占位才说明模型没有这档额度。
func (s quotaScope) modelPool(model string) (matches, known bool) {
	q, ok := s.models[model]
	if !ok || s.minutes <= 0 {
		return false, false
	}
	for _, w := range q.Windows {
		if w.Key != s.windowKey {
			continue
		}
		if known || w.WindowMinutes <= 0 {
			return false, false
		}
		matches, known = w.WindowMinutes == s.minutes, true
	}
	if known {
		return matches, true
	}
	name := "X-Codex-" + strings.TrimPrefix(s.windowKey, "codex/") + "-Window-Minutes"
	for k, v := range q.Signals {
		if strings.EqualFold(k, name) {
			n, err := strconv.Atoi(strings.TrimSpace(v))
			return false, err == nil && n <= 0
		}
	}
	return false, false
}

func (s quotaScope) supports(w cpaQuotaWindow) bool {
	if s.credential != "" {
		return true
	}
	if s.endpoint == "" && s.account == "" {
		return false
	}
	if w.Source == "passive" {
		switch w.Key {
		case "claude/5h", "claude/7d", "codex/primary", "codex/secondary":
			return true
		}
		return false
	}
	// 模型组、额外限额和未知用途的 bucket 不能套用整实例流量。
	if w.Group != "" {
		return false
	}
	switch strings.ToLower(w.Window) {
	case "5h", "7d", "weekly", "monthly", "primary", "secondary":
		return true
	}
	return false
}

type quotaCapacity struct {
	Provisional     bool            `json:"provisional,omitempty"`
	Retained        bool            `json:"retained,omitempty"`
	EstimatedAt     string          `json:"estimated_at,omitempty"`
	Samples         int             `json:"samples,omitempty"`
	Span            int64           `json:"span_seconds,omitempty"`
	RequiredDrop    float64         `json:"required_drop,omitempty"`
	Reason          string          `json:"reason,omitempty"`
	Status          string          `json:"status"`
	Requests        int             `json:"requests,omitempty"`
	Drop            float64         `json:"drop,omitempty"`
	TotalTokens     int64           `json:"total_tokens,omitempty"`
	RemainingTokens *int64          `json:"remaining_tokens,omitempty"`
	Usage           []capacityUsage `json:"usage,omitempty"`
}

func (c *quotaCapacity) reliable() bool {
	return c.Status == "estimated" && !c.Provisional && !c.Retained
}

type capacityUsage struct {
	ServiceTier          string          `json:"service_tier,omitempty"`
	EffectiveServiceTier string          `json:"effective_service_tier,omitempty"`
	ResponseServiceTier  string          `json:"response_service_tier,omitempty"`
	Billing              *pricing.Charge `json:"billing,omitempty"`
	Requests             int64           `json:"requests,omitempty"`
	Incomplete           bool            `json:"incomplete,omitempty"`
	Failed               bool            `json:"failed,omitempty"`
	Model                string          `json:"upstream_model_id"`
	Prompt               int64           `json:"prompt_tokens"`
	Completion           int64           `json:"completion_tokens"`
	CacheRead            int64           `json:"cache_read_input_tokens"`
	CacheWrite           int64           `json:"cache_creation_input_tokens"`
}

func estimateCapacity(ctx context.Context, store *metrics.Store, scope quotaScope, samples []metrics.QuotaSample) *quotaCapacity {
	last := samples[len(samples)-1]
	if !last.Attributable {
		return &quotaCapacity{Status: "ambiguous"}
	}
	remaining := last.Remaining
	minDrop := .05
	lookback := int64(86400)
	switch {
	case scope.minutes >= 10080:
		minDrop = .01
		lookback = 7 * 86400
	case scope.minutes == 300 || scope.minutes == 1440:
		minDrop = .03
	}
	// 被动读数只在实际调用时前进。仅当逐账号用量通道持续覆盖、重置边界已知时，
	// 允许周/月容量跨越空闲时段。短期速度预测和历史回测仍执行十分钟断采规则。
	gap := int64(quotaGapSeconds)
	if scope.minutes >= 10080 && scope.account != "" && scope.since > 0 && last.Reset > last.At {
		gap = lookback
	}
	segment := segmentWithinGap(samples, max(last.At-lookback, scope.since), gap)
	for i := len(segment) - 2; i >= 0; i-- {
		if !segment[i].Attributable {
			segment = segment[i+1:]
			break
		}
	}
	if scope.account != "" {
		// 巡检通常晚于最近一次出队，校准只用已覆盖的观测点，不把尚未出队的执行当零。
		for len(segment) > 0 && segment[len(segment)-1].At > scope.until {
			segment = segment[:len(segment)-1]
		}
		if len(segment) == 0 {
			return &quotaCapacity{Status: "insufficient", Reason: "coverage"}
		}
		last = segment[len(segment)-1]
	}
	first := segment[0]
	drop := first.Remaining - last.Remaining
	info := &quotaCapacity{Status: "insufficient", RequiredDrop: minDrop, Drop: drop, Samples: len(segment), Span: last.At - first.At}
	switch {
	case last.Reset <= last.At:
		info.Reason = "reset"
	case len(segment) < 3:
		info.Reason = "samples"
	case info.Span < 600:
		info.Reason = "span"
	case drop+1e-9 < minDrop:
		info.Reason = "drop"
	}
	if info.Reason != "" {
		return info
	}
	var rows []metrics.QuotaRequest
	var err error
	if scope.account != "" {
		rows, err = store.CPAUsage(ctx, scope.account, first.At, last.At)
	} else {
		rows, err = store.QuotaUsage(ctx, scope.endpoint, scope.credential, first.At, last.At)
	}
	if err != nil {
		return &quotaCapacity{Status: "incomplete"}
	}
	// 不能把缺乏归属证据的模型默认为共享当前额度池。
	rows, ok := scope.filterRows(rows)
	if !ok {
		return &quotaCapacity{Status: "ambiguous", Reason: "mixed"}
	}
	// 缺用量的一次尝试不能简单扣掉，降幅仍可能包含它。从其后的首个快照重新校准。
	for i := len(rows) - 1; i >= 0; i-- {
		if validCapacityRequest(rows[i]) {
			continue
		}
		invalid := &quotaCapacity{Status: "incomplete"}
		n := sort.Search(len(segment), func(j int) bool { return segment[j].At >= rows[i].At })
		if n >= len(segment)-2 {
			return invalid
		}
		segment = segment[n:]
		first = segment[0]
		drop = first.Remaining - last.Remaining
		info.Span = last.At - first.At
		if info.Span < 600 || drop+1e-9 < minDrop {
			return invalid
		}
		rows = rows[sort.Search(len(rows), func(j int) bool { return rows[j].At > first.At }):]
		break
	}
	store.PriceRequests(rows)
	c := calibrateCapacity(segment, rows, drop)
	c.Samples, c.Span, c.RequiredDrop = len(segment), info.Span, minDrop
	if c.Status == "insufficient" {
		c.Reason = "requests"
		c.Requests = len(rows)
		c.Drop = drop
	}
	// 整数百分比带来的舍入误差在小降幅时很大，初估不写历史也不汇入池总量。
	c.Provisional = c.Status == "estimated" && drop+1e-9 < .05
	if c.RemainingTokens != nil && remaining != last.Remaining {
		*c.RemainingTokens = int64(math.Round(float64(c.TotalTokens) * remaining))
	}
	return c
}

func validCapacityRequest(r metrics.QuotaRequest) bool {
	return r.Success && !r.Incomplete && strings.TrimSpace(r.Model) != "" && r.Prompt >= 0 && r.Completion >= 0 && r.CacheRead >= 0 && r.CacheWrite >= 0 &&
		r.CacheRead <= r.Prompt-r.CacheWrite && r.Prompt+r.Completion > 0 && r.Prompt+r.Completion <= 1<<40
}

// 请求在结束时入库，快照可能延迟。允许下降区间前后两分钟偏差，仍找不到请求时
// 可能有外部客户端或漏记，整段不参与外推。并发的外部用量无法仅凭快照排除。
func calibrateCapacity(segment []metrics.QuotaSample, rows []metrics.QuotaRequest, drop float64) *quotaCapacity {
	var j int
	for i := 1; i < len(segment); i++ {
		if segment[i].Remaining >= segment[i-1].Remaining {
			continue
		}
		for j < len(rows) && rows[j].At < segment[i-1].At-120 {
			j++
		}
		if j == len(rows) || rows[j].At > segment[i].At+120 {
			return &quotaCapacity{Status: "external"}
		}
	}
	byModel := make(map[string]*capacityUsage)
	var tokens int64
	for _, r := range rows {
		// 失败、无 usage、缓存与输入矛盾都不能按零成本处理。
		if !validCapacityRequest(r) {
			return &quotaCapacity{Status: "incomplete"}
		}
		u := byModel[r.Model]
		if u == nil {
			u = &capacityUsage{Model: r.Model}
			byModel[r.Model] = u
		}
		u.Prompt += r.Prompt
		u.Completion += r.Completion
		u.CacheRead += r.CacheRead
		u.CacheWrite += r.CacheWrite
		if r.Billed != nil {
			if u.Billing == nil {
				u.Billing = &pricing.Charge{}
			}
			u.Billing.Add(*r.Billed)
		}
		tokens += r.Prompt + r.Completion
	}
	if len(rows) < 3 {
		return &quotaCapacity{Status: "insufficient"}
	}
	total := float64(tokens) / drop
	left := int64(math.Round(total * segment[len(segment)-1].Remaining))
	c := &quotaCapacity{Status: "estimated", Requests: len(rows), Drop: drop, TotalTokens: int64(math.Round(total)), RemainingTokens: &left}
	for _, u := range byModel {
		c.Usage = append(c.Usage, *u)
	}
	sort.Slice(c.Usage, func(i, j int) bool { return c.Usage[i].Model < c.Usage[j].Model })
	return c
}
