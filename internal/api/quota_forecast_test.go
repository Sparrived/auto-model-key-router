package api

import (
	"testing"
	"time"

	"github.com/Sparrived/auto-model-key-router/internal/metrics"
)

func TestForecastQuota(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	at := now.Unix()
	samples := []metrics.QuotaSample{
		{At: at - 1200, Remaining: .75, Reset: at + 3602},
		{At: at - 600, Remaining: .625, Reset: at + 3600},
		{At: at, Remaining: .5, Reset: at + 3600},
	}
	f := forecastQuota(samples, now.Add(time.Minute))
	if f.Status != "early" || f.ExhaustAt != "2026-12-22T12:40:00Z" ||
		f.RatePerHour == nil || *f.RatePerHour != .75 || f.BudgetPerHour == nil || *f.BudgetPerHour != .5 {
		t.Fatalf("unexpected forecast: %+v", f)
	}
	for _, tc := range []struct {
		name   string
		change func([]metrics.QuotaSample)
		want   string
	}{
		{"exactly at reset", func(s []metrics.QuotaSample) {
			for i := range s {
				s[i].Reset = at + 2400
			}
		}, "sustainable"},
		{"no reset", func(s []metrics.QuotaSample) {
			for i := range s {
				s[i].Reset = 0
			}
		}, "unknown"},
		{"reset moved", func(s []metrics.QuotaSample) { s[2].Reset += 3600 }, "warming"},
		{"refill", func(s []metrics.QuotaSample) { s[1].Remaining = .9 }, "warming"},
		{"gap", func(s []metrics.QuotaSample) { s[0].At-- }, "warming"},
		{"flat", func(s []metrics.QuotaSample) { s[0].Remaining, s[1].Remaining = .5, .5 }, "idle"},
		{"empty", func(s []metrics.QuotaSample) { s[2].Remaining = 0 }, "exhausted"},
		{"past reset", func(s []metrics.QuotaSample) { s[2].Reset = at }, "stale"},
	} {
		s := append([]metrics.QuotaSample(nil), samples...)
		tc.change(s)
		got := forecastQuota(s, now)
		if got.Status != tc.want || got.ExhaustAt != "" || (tc.want == "warming" && got.RatePerHour != nil) {
			t.Errorf("%s: want %s without ETA, got %+v", tc.name, tc.want, got)
		}
	}
	if got := forecastQuota(samples, now.Add(10*time.Minute)); got.Status != "stale" || got.RatePerHour != nil {
		t.Errorf("old observation yielded forecast: %+v", got)
	}
}

func TestForecastQuotaTrend(t *testing.T) {
	now := time.Unix(1800000000, 0)
	var samples []metrics.QuotaSample
	for i := 65; i >= 0; i-- {
		samples = append(samples, metrics.QuotaSample{At: now.Unix() - int64(i*60), Remaining: float64(i+1) / 100})
	}
	trend := forecastQuota(samples, now).Trend
	if len(trend) < 2 || len(trend) > 13 || trend[0].Remaining != .61 || trend[len(trend)-1].Remaining != .01 {
		t.Fatalf("expected bounded trend with both endpoints: %+v", trend)
	}
}
