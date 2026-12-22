package api

import (
	"math"
	"path/filepath"
	"testing"

	"github.com/Sparrived/auto-model-key-router/internal/metrics"
)

func TestQuotaAnalysisCapacityByCycle(t *testing.T) {
	store, err := metrics.Open(filepath.Join(t.TempDir(), "quota.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	const base = 1800000000
	add := func(reset, tokens int64, drop float64) *quotaAnalysis {
		p := metrics.QuotaSample{Key: "a", At: reset - 600, Reset: reset, Attributable: true}
		f := &quotaForecast{Capacity: &quotaCapacity{Status: "estimated", TotalTokens: tokens, Drop: drop}}
		return analyzeQuota(t.Context(), store, []metrics.QuotaSample{p}, f)
	}
	if a := add(base, 1000, .1); a != nil {
		t.Fatalf("当前周期不能用于自身校准：%+v", a)
	}
	add(base+1, 100, .3)
	add(base+2, 500, .2)
	if a := add(base+3600, 110, .2); a == nil || a.Cycles != 1 || a.TypicalTokens != 100 || a.Confidence != "low" {
		t.Fatalf("重置抖动和重复刷新应取最大降幅：%+v", a)
	}
	add(base+7200, 1000, .1)
	if a := add(base+10800, 105, .1); a == nil || a.Cycles != 3 || a.TypicalTokens != 110 || a.Confidence != "medium" {
		t.Fatalf("中位数应抵抗离群周期：%+v", a)
	}
	add(base+14400, 105, .1)
	if a := add(base+18000, 100, .1); a == nil || a.Cycles != 5 || a.TypicalTokens != 105 || a.Confidence != "high" {
		t.Fatalf("稳定周期的可信度错误：%+v", a)
	}
	if a := add(base+91*86400, 100, .1); a != nil {
		t.Fatalf("历史已过期：%+v", a)
	}
}

func TestQuotaBacktestRespectsTimeAndContinuity(t *testing.T) {
	var samples []metrics.QuotaSample
	for i := 0; i <= 8; i++ {
		samples = append(samples, metrics.QuotaSample{Key: "a", At: 100 + int64(i)*300, Reset: 5000, Remaining: 1 - .05*float64(min(i, 2))})
	}
	// 前 10 分钟下降 10 个百分点，接下来 30 分钟持平；偷看未来会低估误差。
	got := analyzeQuota(t.Context(), nil, samples, &quotaForecast{})
	if got == nil || got.Backtests != 1 || got.MAE == nil || math.Abs(*got.MAE-.3) > 1e-9 {
		t.Fatalf("30 分钟回放使用了错误的时间范围：%+v", got)
	}
	for _, change := range []func([]metrics.QuotaSample){
		func(s []metrics.QuotaSample) { s[6].Reset += 1000 },
		func(s []metrics.QuotaSample) { s[6].Remaining = 1 },
		func(s []metrics.QuotaSample) { s[8].At += 301 },
		func(s []metrics.QuotaSample) {
			for i := range s {
				s[i].Reset = s[len(s)-1].At
			}
		},
	} {
		s := append([]metrics.QuotaSample(nil), samples...)
		change(s)
		if a := analyzeQuota(t.Context(), nil, s, &quotaForecast{}); a != nil && a.Backtests != 0 {
			t.Fatalf("不能跨改期、回升、断采或重置回测：%+v", a)
		}
	}
	for i := 9; i <= 14; i++ {
		samples = append(samples, metrics.QuotaSample{Key: "a", At: 100 + int64(i)*300, Reset: 5000, Remaining: .9})
	}
	if a := analyzeQuota(t.Context(), nil, samples, &quotaForecast{}); a == nil || a.Backtests != 2 || a.MAE == nil || math.Abs(*a.MAE-.1875) > 1e-9 {
		t.Fatalf("回测段不应密集重叠：%+v", a)
	}
}

func TestQuotaUtilizationOnlyNearFinishedReset(t *testing.T) {
	s := []metrics.QuotaSample{
		{At: 100, Reset: 1000, Remaining: .1}, // 太早断采
		{At: 1200, Reset: 1500, Remaining: .9},
		{At: 1400, Reset: 1500, Remaining: .4},
		{At: 2200, Reset: 2500, Remaining: 1},
		{At: 2500, Reset: 3500, Remaining: .2}, // 尚未结束
	}
	a := analyzeQuota(t.Context(), nil, s, &quotaForecast{})
	if a == nil || a.UtilizationCycles != 2 || a.Utilization == nil || math.Abs(*a.Utilization-.3) > 1e-9 {
		t.Fatalf("只应取重置前十分钟的末次读数：%+v", a)
	}
}
