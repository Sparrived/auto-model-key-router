package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/Sparrived/auto-model-key-router/internal/metrics"
	"github.com/Sparrived/auto-model-key-router/internal/quota"
)

// 分段编码，避免模型组、账号名等本身含分隔符导致串窗。数据库不存原始身份。
func quotaSeriesID(parts ...string) string {
	data, _ := json.Marshal(parts)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// trackQuota 只处理已完成的读数。写入或查询失败不改变看板原值和冻结结果。
func (s *Server) trackQuota(ctx context.Context, report cpaAccountsReport, display bool) {
	if s.WithQuotaHistory == nil {
		return
	}
	s.WithQuotaHistory(func(store *metrics.Store) { s.trackQuotaInStore(ctx, store, report, display) })
}

func (s *Server) trackQuotaInStore(ctx context.Context, store *metrics.Store, report cpaAccountsReport, display bool) {
	now := time.Now()
	states := make([]cpaPollState, len(report.Instances))
	statsCtx, stopStats := context.WithTimeout(ctx, 2*time.Second)
	for i := range report.Instances {
		states[i] = s.accountStats(statsCtx, store, &report.Instances[i], now, display)
	}
	stopStats()
	var samples []metrics.QuotaSample
	var windows []*cpaQuotaWindow
	var scopes []quotaScope
	add := func(id, observed string, offsetMS int64, list []cpaQuotaWindow, scope quotaScope) {
		at := quota.ParseResetText(observed)
		for i := range list {
			w := &list[i]
			w.ObservedAt = observed
			if at.IsZero() || at.After(now) {
				if display {
					w.Forecast = &quotaForecast{Status: "unknown"}
				}
				continue
			}
			series := quotaSeriesID(id, w.Source, w.Group, w.Window, w.Key)
			if strings.HasPrefix(w.Key, "codex/") {
				// 即使缺少时长也使用新命名空间，避免复用旧版混合了不同池的历史。
				series = quotaSeriesID(series, "codex-v2", strconv.Itoa(w.WindowMinutes))
			}
			if w.Resource == "image" {
				series = quotaSeriesID(series, "image")
			}
			p := metrics.QuotaSample{Key: series, At: at.Unix(), Remaining: w.Remaining}
			p.Attributable = scope.supports(*w) && !(w.Remaining > 0 && quota.HardExhausted(quota.Window{Status: w.Status, Remaining: w.Remaining}))
			if reset := quota.ParseResetText(w.ResetAt); !reset.IsZero() {
				p.Reset = reset.Unix() - offsetMS/1000
			}
			samples = append(samples, p)
			windows = append(windows, w)
			current := scope
			current.minutes = capacityMinutes(*w)
			current.windowKey = w.Key
			scopes = append(scopes, current)
		}
	}
	for index, instance := range report.Instances {
		if !instance.OK {
			continue
		}
		counts := map[string]int{}
		for _, a := range instance.Accounts {
			counts[a.AuthIndex]++
		}
		for _, a := range instance.Accounts {
			if a.AuthIndex == "" && a.Name == "" {
				continue
			}
			id := quotaSeriesID("cpa", instance.ID, instance.BaseURL, a.Provider, a.AuthIndex, a.Name, a.ProjectID, a.Email, a.Plan, a.TierID)
			scope := quotaScope{models: a.ModelQuotas}
			if instance.collectUsage && !a.Disabled && a.AuthIndex != "" && counts[a.AuthIndex] == 1 {
				scope.account = quotaSeriesID(cpaUsageID(instance.ID, instance.BaseURL), a.AuthIndex)
				if state := states[index]; state.status == "active" {
					scope.since, scope.until = state.since, state.until
				}
			} else if !instance.collectUsage && len(instance.Accounts) == 1 && !a.Disabled {
				scope.endpoint, _ = quota.UsageIDs(instance.BaseURL, "")
			}
			markQuotaResources(a)
			add(id, a.quotaObservedAt, a.ServerTimeOffsetMs, a.Windows, scope)
			for model, q := range a.ModelQuotas {
				for i, w := range q.Windows {
					// 同档模型共享账号池历史；最后一次调用切到生图时，仍能在逐模型区域查看文本池。
					// 各模型仍以自身观测时间为终点，不借用其它模型更新的读数。
					if strings.HasPrefix(w.Key, "codex/") && w.WindowMinutes > 0 && scope.supports(w) {
						add(id, q.ObservedAt, 0, q.Windows[i:i+1], scope)
					} else {
						add(quotaSeriesID(id, model), q.ObservedAt, 0, q.Windows[i:i+1], quotaScope{})
					}
				}
			}
		}
	}
	for _, sub := range report.Subscriptions {
		if sub.OK && sub.historyID != "" {
			add(quotaSeriesID("subscription", sub.historyID, sub.Account, sub.Plan, sub.TierID), sub.ObservedAt, 0, sub.Windows, quotaScope{credential: sub.usageCredential})
		}
	}
	if len(samples) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := store.RecordQuotaSamples(ctx, samples); err != nil {
		s.logger().Warn("额度快照写入失败", "error", err)
		return
	}
	// 先为全部窗口生成短期预测，再花剩余预算读长历史，避免大实例挤掉后续账号的基本读数。
	if display {
		for i, sample := range samples {
			history, err := store.QuotaHistory(ctx, sample.Key, now.Add(-time.Hour).Unix())
			if err != nil {
				return
			}
			for len(history) > 0 && history[len(history)-1].At >= sample.At {
				history = history[:len(history)-1]
			}
			w := windows[i]
			w.Forecast = forecastQuota(append(history, sample), now)
			if w.Forecast.Status != "stale" && quota.HardExhausted(quota.Window{Status: w.Status, Remaining: w.Remaining}) {
				w.Forecast = &quotaForecast{Status: "exhausted", Trend: w.Forecast.Trend}
			}
		}
	}
	for i, sample := range samples {
		if !display && (!sample.Attributable || sample.Reset <= now.Unix() || now.Unix()-sample.At >= quotaGapSeconds) {
			continue
		}
		w := windows[i]
		lookback := 24 * time.Hour
		if display || scopes[i].minutes >= 7*1440 {
			lookback *= 7
		}
		history, err := store.QuotaHistory(ctx, sample.Key, now.Add(-lookback).Unix())
		if err != nil {
			s.logger().Warn("额度历史查询失败", "error", err)
			return
		}
		// 并发巡检可能先写入更新的观测。预测终点必须与本次页面读数一致。
		for len(history) > 0 && history[len(history)-1].At >= sample.At {
			if p := history[len(history)-1]; p.At == sample.At && !p.Attributable {
				sample.Attributable = false
			}
			history = history[:len(history)-1]
		}
		segment := append(history, sample)
		if w.Resource == "image" {
			w.ImageQuota = imageQuotaForWindow(ctx, store, scopes[i], segment, now.Unix())
			if display {
				w.Forecast.Analysis = analyzeQuota(ctx, nil, segment, w.Forecast)
			}
			continue
		}
		if !display {
			// 关闭看板后仍积累历史周期代表值，无需生成趋势图或回放。
			c := estimateCapacity(ctx, store, scopes[i], segment)
			if c.reliable() {
				_ = store.RecordQuotaCapacity(ctx, sample, c.Drop, c.TotalTokens)
			}
			continue
		}
		if w.Forecast.Status != "stale" && ctx.Err() == nil {
			c := estimateCapacity(ctx, store, scopes[i], segment)
			w.Forecast.Capacity = c
			if c.Status == "insufficient" && sample.Attributable && sample.Reset > sample.At && c.Reason != "coverage" {
				if n, at := store.CurrentQuotaCapacity(ctx, sample); n > 0 {
					left := int64(math.Round(float64(n) * sample.Remaining))
					c.Status, c.Retained, c.EstimatedAt = "estimated", true, time.Unix(at, 0).UTC().Format(time.RFC3339)
					c.TotalTokens, c.RemainingTokens = n, &left
				}
			}
		}
		w.Forecast.Analysis = analyzeQuota(ctx, store, segment, w.Forecast)
	}
}
