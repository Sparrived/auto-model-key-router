package api

import (
	"context"
	"math"
	"time"

	"github.com/Sparrived/auto-model-key-router/internal/metrics"
)

type quotaAnalysis struct {
	TypicalTokens     int64    `json:"typical_tokens,omitempty"`
	Cycles            int      `json:"cycles,omitempty"`
	Confidence        string   `json:"confidence,omitempty"`
	Backtests         int      `json:"backtests,omitempty"`
	MAE               *float64 `json:"mae,omitempty"`
	Utilization       *float64 `json:"utilization,omitempty"`
	UtilizationCycles int      `json:"utilization_cycles,omitempty"`
}

// analyzeQuota 仅在展示时调用。回测与利用率依靠快照本身，不依赖账号用量归属。
func analyzeQuota(ctx context.Context, store *metrics.Store, samples []metrics.QuotaSample, forecast *quotaForecast) *quotaAnalysis {
	if len(samples) == 0 || forecast == nil {
		return nil
	}
	var a quotaAnalysis
	a.backtest(samples)
	a.utilization(samples)
	last := samples[len(samples)-1]
	if store != nil && last.Key != "" && forecast.Status != "stale" {
		if c := forecast.Capacity; c != nil && c.Status == "estimated" {
			// 校准失败不覆盖当前估计，也不影响回测与已保存的历史。
			_ = store.RecordQuotaCapacity(ctx, last, c.Drop, c.TotalTokens)
		}
		if totals, err := store.QuotaCapacityHistory(ctx, last.Key, last.At); err == nil && len(totals) > 0 {
			a.calibrate(totals)
		}
	}
	if a.Cycles+a.Backtests+a.UtilizationCycles == 0 {
		return nil
	}
	return &a
}

// totals 来自升序查询。置信度仅描述历史容量的一致性，不是统计置信区间。
func (a *quotaAnalysis) calibrate(totals []int64) {
	n := len(totals)
	a.Cycles = n
	lo, hi := totals[(n-1)/2], totals[n/2]
	a.TypicalTokens = lo + (hi-lo)/2
	var stable int
	for _, t := range totals {
		if math.Abs(float64(t-a.TypicalTokens)) <= 0.2*float64(a.TypicalTokens) {
			stable++
		}
	}
	a.Confidence = "low"
	if n >= 5 && stable*5 >= n*4 {
		a.Confidence = "high"
	} else if n >= 3 && stable*3 >= n*2 {
		a.Confidence = "medium"
	}
}

// 逐段回放，每个起点只看截至当时的快照；同一段成功比较后从目标点重新起算，
// 防止高频刷新制造大量重叠样本。最多接受目标后一分钟内的实测，不插值。
func (a *quotaAnalysis) backtest(samples []metrics.QuotaSample) {
	const horizon = 30 * 60
	var sum float64
	for len(samples) > 0 {
		seg := quotaSegment(samples, 0)
		samples = samples[:len(samples)-len(seg)]
		for i, j := 2, 3; i < len(seg); i++ {
			p := seg[i]
			target := p.At + horizon
			if p.Reset <= target || p.At-seg[0].At < quotaGapSeconds || p.Remaining <= 0 {
				continue
			}
			for j < len(seg) && seg[j].At < target {
				j++
			}
			if j == len(seg) {
				break
			}
			actual := seg[j]
			if actual.At > target+60 || actual.At >= min(actual.Reset, p.Reset) || actual.Remaining < 0 {
				continue
			}
			f := forecastQuota(seg[:i+1], time.Unix(p.At, 0))
			if f.RatePerHour == nil {
				continue
			}
			prediction := max(0, p.Remaining-*f.RatePerHour/2)
			sum += math.Abs(prediction - actual.Remaining)
			a.Backtests++
			i = j - 1
		}
	}
	if a.Backtests > 0 {
		mae := sum / float64(a.Backtests)
		a.MAE = &mae
	}
}

// 利用率只需重置前的末次有效读数。太早断采或提前改期不能当作正常周期结束。
func (a *quotaAnalysis) utilization(samples []metrics.QuotaSample) {
	var sum float64
	for i := 1; i < len(samples); i++ {
		p, next := samples[i-1], samples[i]
		if p.Reset <= p.At || p.Reset-p.At > quotaGapSeconds || next.At < p.Reset ||
			next.Key != p.Key || !(p.Remaining >= 0 && p.Remaining <= 1) {
			continue
		}
		sum += 1 - p.Remaining
		a.UtilizationCycles++
	}
	if a.UtilizationCycles > 0 {
		used := sum / float64(a.UtilizationCycles)
		a.Utilization = &used
	}
}
