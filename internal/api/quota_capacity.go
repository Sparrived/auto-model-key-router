package api

import (
	"context"
	"math"
	"sort"
	"strings"

	"github.com/Sparrived/auto-model-key-router/internal/metrics"
)

// 单账号可按端点归集；开启队列后只用该账号连续覆盖的执行记录。
type quotaScope struct {
	endpoint, credential, account string
	since, until                  int64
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
	Status          string          `json:"status"`
	Requests        int             `json:"requests,omitempty"`
	Drop            float64         `json:"drop,omitempty"`
	TotalTokens     int64           `json:"total_tokens,omitempty"`
	RemainingTokens *int64          `json:"remaining_tokens,omitempty"`
	Usage           []capacityUsage `json:"usage,omitempty"`
}

type capacityUsage struct {
	Model      string `json:"upstream_model_id"`
	Prompt     int64  `json:"prompt_tokens"`
	Completion int64  `json:"completion_tokens"`
	CacheRead  int64  `json:"cache_read_input_tokens"`
	CacheWrite int64  `json:"cache_creation_input_tokens"`
}

func estimateCapacity(ctx context.Context, store *metrics.Store, scope quotaScope, samples []metrics.QuotaSample) *quotaCapacity {
	last := samples[len(samples)-1]
	if !last.Attributable {
		return &quotaCapacity{Status: "ambiguous"}
	}
	remaining := last.Remaining
	segment := quotaSegment(samples, max(last.At-86400, scope.since))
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
			return &quotaCapacity{Status: "insufficient"}
		}
		last = segment[len(segment)-1]
	}
	first := segment[0]
	drop := first.Remaining - last.Remaining
	// 微小降幅会放大百分比取整误差；未知重置边界时也不猜整窗容量。
	if last.Reset <= last.At || len(segment) < 3 || last.At-first.At < 600 || drop+1e-9 < .05 {
		return &quotaCapacity{Status: "insufficient"}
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
	c := calibrateCapacity(segment, rows, drop)
	if c.RemainingTokens != nil && remaining != last.Remaining {
		*c.RemainingTokens = int64(math.Round(float64(c.TotalTokens) * remaining))
	}
	return c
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
		if !r.Success || r.Incomplete || strings.TrimSpace(r.Model) == "" || r.Prompt < 0 || r.Completion < 0 || r.CacheRead < 0 || r.CacheWrite < 0 ||
			r.CacheRead > r.Prompt-r.CacheWrite || r.Prompt+r.Completion <= 0 || r.Prompt+r.Completion > 1<<40 {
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
