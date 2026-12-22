package api

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/Sparrived/auto-model-key-router/internal/metrics"
)

func TestCodexHistorySurvivesImageAndGap(t *testing.T) {
	store, err := metrics.Open(filepath.Join(t.TempDir(), "quota.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	s := Server{WithQuotaHistory: func(f func(*metrics.Store)) { f(store) }}
	now := time.Now().UTC().Truncate(time.Second)
	read := func(minute, minutes int, remaining float64) *quotaForecast {
		at := now.Add(time.Duration(minute) * time.Minute)
		w := cpaQuotaWindow{Key: "codex/primary", Window: "primary", WindowMinutes: minutes, Source: "passive", Remaining: remaining, ResetAt: now.Add(time.Hour).Format(time.RFC3339)}
		a := cpaAccount{AuthIndex: "a", Provider: "codex", quotaObservedAt: at.Format(time.RFC3339), Windows: []cpaQuotaWindow{w}}
		s.trackQuota(t.Context(), cpaAccountsReport{Instances: []cpaInstanceAccountReport{{ID: "i", BaseURL: "http://localhost", OK: true, Accounts: []cpaAccount{a}}}}, true)
		return a.Windows[0].Forecast
	}
	read(-12, 300, .92)
	read(-7, 300, .90)
	read(-6, 1440, 1)
	f := read(-2, 300, .89)
	if len(f.Trend) != 3 || f.RatePerHour == nil || !closeTo(*f.RatePerHour, .18) {
		t.Fatalf("生图不应污染文本历史: %+v", f)
	}
}

func TestQuotaHistoryFromInspectionToDashboard(t *testing.T) {
	store, err := metrics.Open(filepath.Join(t.TempDir(), "metrics.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	s := &Server{WithQuotaHistory: func(use func(*metrics.Store)) { use(store) }}
	now := time.Now().UTC().Truncate(time.Second)
	reset := now.Add(time.Hour).Format(time.RFC3339)
	var report cpaAccountsReport
	for i := 0; i <= 2; i++ {
		at := now.Add(time.Duration(i-2) * 5 * time.Minute).Format(time.RFC3339)
		account := cpaAccount{AuthIndex: "a", quotaObservedAt: at, Windows: []cpaQuotaWindow{
			{Key: "5h", Source: "passive", Remaining: .8 - .2*float64(i), ResetAt: reset},
		}}
		sub := subscriptionEntry{OK: true, historyID: "sub", ObservedAt: at, Windows: []cpaQuotaWindow{
			{Key: "5h", Source: "quota", Remaining: .8, ResetAt: reset},
		}}
		report = cpaAccountsReport{
			Instances:     []cpaInstanceAccountReport{{OK: true, ID: "instance", Accounts: []cpaAccount{account}}},
			Subscriptions: []subscriptionEntry{sub},
		}
		s.trackQuota(t.Context(), report, i == 2)
	}
	a := &report.Instances[0].Accounts[0]
	if f := a.Windows[0].Forecast; f == nil || f.Status != "early" || len(f.Trend) != 3 {
		t.Fatalf("看板没有复用巡检样本: %+v", f)
	}
	if f := report.Subscriptions[0].Windows[0].Forecast; f == nil || f.Status != "idle" {
		t.Fatalf("直接订阅应独立计算: %+v", f)
	}
	a.quotaObservedAt = now.Add(-15 * time.Minute).Format(time.RFC3339)
	s.trackQuota(t.Context(), report, true)
	if f := a.Windows[0].Forecast; f == nil || f.Status != "stale" {
		t.Fatalf("不能用页面时间或更新的数据库记录替代被动观测: %+v", f)
	}
}
