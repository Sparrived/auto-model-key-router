package api

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/Sparrived/auto-model-key-router/internal/canonical"
	"github.com/Sparrived/auto-model-key-router/internal/metrics"
	"github.com/Sparrived/auto-model-key-router/internal/quota"
)

func TestCapacityFromAttributedRequests(t *testing.T) {
	store, err := metrics.Open(filepath.Join(t.TempDir(), "metrics.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	s := &Server{WithQuotaHistory: func(use func(*metrics.Store)) { use(store) }}
	now := time.Now().Truncate(time.Second)
	clock := now
	defer metrics.SetNowForTest(func() time.Time { return clock })()
	endpoint, _ := quota.UsageIDs("https://EXAMPLE.com/", "test")
	_, credential := quota.UsageIDs("https://opencode.ai/zen/go/v1", "test")
	model, status := "upstream", int64(200)
	usage, err := canonical.ParseString(`{"input_tokens":50,"cache_read_input_tokens":30,"cache_creation_input_tokens":10,"output_tokens":10}`)
	if err != nil {
		t.Fatal(err)
	}
	for _, minute := range []int{9, 7, 2} {
		clock = now.Add(-time.Duration(minute) * time.Minute)
		for _, p := range []metrics.RecordParams{{QuotaEndpoint: endpoint}, {QuotaCredential: credential}, {QuotaCredential: "different"}} {
			p.StatusCode, p.UpstreamModelID, p.Usage = &status, &model, usage
			if err := store.Record(p); err != nil {
				t.Fatal(err)
			}
		}
	}
	clock = now
	var report cpaAccountsReport
	for i, remaining := range []float64{.9, .8, .7} {
		at := now.Add(time.Duration(i-2) * 5 * time.Minute).Format(time.RFC3339)
		w := cpaQuotaWindow{Key: "5h", Window: "5h", Source: "quota", Remaining: remaining, ResetAt: now.Add(time.Hour).Format(time.RFC3339)}
		a := cpaAccount{AuthIndex: "a", quotaObservedAt: at, Windows: []cpaQuotaWindow{w}}
		report = cpaAccountsReport{
			Instances:     []cpaInstanceAccountReport{{OK: true, BaseURL: "https://example.com", Accounts: []cpaAccount{a}}},
			Subscriptions: []subscriptionEntry{{OK: true, historyID: "sub", usageCredential: credential, ObservedAt: at, Windows: []cpaQuotaWindow{w}}},
		}
		s.trackQuota(t.Context(), report, i == 2)
	}
	inst := &report.Instances[0]
	for _, w := range []cpaQuotaWindow{inst.Accounts[0].Windows[0], report.Subscriptions[0].Windows[0]} {
		c := w.Forecast.Capacity
		if c == nil || c.Status != "estimated" || c.Requests != 3 || c.TotalTokens != 1500 || c.RemainingTokens == nil || *c.RemainingTokens != 1050 || len(c.Usage) != 1 || c.Usage[0].CacheRead != 90 || c.Usage[0].CacheWrite != 30 {
			t.Fatalf("归属、缓存或比例反推错误: %+v", c)
		}
	}
	inst.Accounts = append(inst.Accounts, cpaAccount{AuthIndex: "b", Disabled: true})
	s.trackQuota(t.Context(), report, true)
	if c := inst.Accounts[0].Windows[0].Forecast.Capacity; c.Status != "ambiguous" || c.RemainingTokens != nil {
		t.Fatalf("不能均摊多账号用量: %+v", c)
	}
}

func TestCapacityRejectsUnreliableSamples(t *testing.T) {
	segment := []metrics.QuotaSample{{At: 100, Remaining: .9}, {At: 400, Remaining: .8}, {At: 700, Remaining: .7}}
	r := metrics.QuotaRequest{At: 200, Success: true, Model: "m", Prompt: 50}
	rows := []metrics.QuotaRequest{r, r, r}
	if got := calibrateCapacity(segment, rows, .2); got.Status != "external" {
		t.Fatalf("下降区间没有请求: %+v", got)
	}
	rows[2].At = 650
	rows[2].Prompt = 0
	if got := calibrateCapacity(segment, rows, .2); got.Status != "incomplete" {
		t.Fatalf("缺失用量不可算零: %+v", got)
	}
}
