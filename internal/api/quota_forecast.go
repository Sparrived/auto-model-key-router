package api

import (
	"math"
	"time"

	"github.com/Sparrived/auto-model-key-router/internal/metrics"
)

type quotaForecast struct {
	Analysis *quotaAnalysis `json:"analysis,omitempty"`
	Capacity *quotaCapacity `json:"capacity,omitempty"`

	Status        string            `json:"status"`
	RatePerHour   *float64          `json:"rate_per_hour,omitempty"`
	BudgetPerHour *float64          `json:"budget_per_hour,omitempty"`
	ExhaustAt     string            `json:"exhaust_at,omitempty"`
	Trend         []quotaTrendPoint `json:"trend,omitempty"`
}

type quotaTrendPoint struct {
	At        string  `json:"at"`
	Remaining float64 `json:"remaining"`
}

const quotaGapSeconds = 600

// quotaSegment 从当前观测向前截取同一周期的连续段。调用者提供非空升序样本。
func quotaSegment(samples []metrics.QuotaSample, since int64) []metrics.QuotaSample {
	return segmentWithinGap(samples, since, quotaGapSeconds)
}

func segmentWithinGap(samples []metrics.QuotaSample, since, maxGap int64) []metrics.QuotaSample {
	latest := samples[len(samples)-1]
	// 回升可能是手动重置或滚动释放；断采期间也不能假定额度连续。
	start := len(samples) - 1
	for start > 0 {
		prev, next := samples[start-1], samples[start]
		// 相对秒数换算的重置时间可能有两秒抖动，未知与已知窗口不得混用。
		if prev.Reset != next.Reset && (prev.Reset <= 0 || next.Reset <= 0 || math.Abs(float64(prev.Reset-next.Reset)) > 2) {
			break
		}
		if prev.Key != latest.Key || prev.At < since || prev.At >= next.At || next.At-prev.At > maxGap ||
			!(prev.Remaining >= next.Remaining && prev.Remaining <= 1) {
			break
		}
		start--
	}
	return samples[start:]
}

// forecastQuota 只外推最近一小时内连续观测到的同一段额度。速率和预算均为比例/小时。
func forecastQuota(samples []metrics.QuotaSample, now time.Time) *quotaForecast {
	f := &quotaForecast{Status: "unknown"}
	if len(samples) == 0 {
		return f
	}
	latest := samples[len(samples)-1]
	if latest.At <= 0 || latest.At > now.Unix() || latest.Reset < 0 || !(latest.Remaining >= 0 && latest.Remaining <= 1) {
		return f
	}
	if now.Unix()-latest.At >= quotaGapSeconds || (latest.Reset > 0 && latest.Reset <= now.Unix()) {
		f.Status = "stale"
		return f
	}
	segment := quotaSegment(samples, now.Unix()-3600)
	// 按下标等距抽取，始终保留首尾；计算仍用原始观测时间。
	n := min(len(segment), 13)
	f.Trend = make([]quotaTrendPoint, n)
	for i := range f.Trend {
		s := segment[i*(len(segment)-1)/max(1, n-1)]
		f.Trend[i] = quotaTrendPoint{At: time.Unix(s.At, 0).UTC().Format(time.RFC3339), Remaining: s.Remaining}
	}
	if latest.Remaining == 0 {
		f.Status = "exhausted"
		return f
	}
	if latest.Reset > 0 {
		budget := latest.Remaining * 3600 / float64(latest.Reset-latest.At)
		f.BudgetPerHour = &budget
	}
	span := latest.At - segment[0].At
	if len(segment) < 3 || span < quotaGapSeconds {
		f.Status = "warming"
		return f
	}
	rate := (segment[0].Remaining - latest.Remaining) * 3600 / float64(span)
	f.RatePerHour = &rate
	if rate == 0 {
		f.Status = "idle"
	} else if f.BudgetPerHour != nil {
		// 仅在预计先于重置耗尽时给出时间，不能把已过期的推算当作真实耗尽。
		seconds := math.Round(latest.Remaining * 3600 / rate)
		if seconds >= float64(latest.Reset-latest.At) {
			f.Status = "sustainable"
		} else if seconds > float64(now.Unix()-latest.At) {
			f.Status = "early"
			f.ExhaustAt = time.Unix(latest.At+int64(seconds), 0).UTC().Format(time.RFC3339)
		}
	}
	return f
}
