package api

import (
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/Sparrived/auto-model-key-router/internal/canonical"
	"github.com/Sparrived/auto-model-key-router/internal/metrics"
	"github.com/Sparrived/auto-model-key-router/internal/quota"
)

func TestCodexPoolsAndProvisionalCapacity(t *testing.T) {
	store, err := metrics.Open(filepath.Join(t.TempDir(), "quota.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Now().Unix()
	const primary = "codex/primary"
	window := func(minutes int) cpaModelQuota {
		return cpaModelQuota{Windows: []cpaQuotaWindow{{Key: primary, WindowMinutes: minutes}}}
	}
	scope := quotaScope{account: "a", since: now - 90000, until: now, windowKey: primary, minutes: 10080, models: map[string]cpaModelQuota{"text-a": window(10080), "text-b": window(10080), "image": window(1440)}}
	var rows []metrics.CPAExecution
	for i, model := range []string{"text-a", "image", "text-b", "text-a"} {
		r := metrics.QuotaRequest{At: now - 88000 + int64(i)*29000, Model: model, Success: true, Prompt: 100}
		if i == 0 {
			r.Billing.EffectiveServiceTier = "ultrafast"
		}
		if model == "image" {
			r.Prompt = 9000
		}
		rows = append(rows, metrics.CPAExecution{Account: "a", Execution: strconv.Itoa(i), QuotaRequest: r})
	}
	if _, err := store.RecordCPAUsage(t.Context(), "inst", rows); err != nil {
		t.Fatal(err)
	}
	var samples []metrics.QuotaSample
	for i, remaining := range []float64{.59, .59, .58} {
		samples = append(samples, metrics.QuotaSample{Key: "week", Remaining: remaining, At: now - 89000 + int64(i)*44500, Reset: now + 3600, Attributable: true})
	}
	c := estimateCapacity(t.Context(), store, scope, samples)
	if !c.Provisional || c.reliable() || c.TotalTokens != 30000 || len(c.Usage) != 2 || c.Requests != 3 {
		t.Fatalf("跨日周额度应只用两个文本模型：%+v", c)
	}
	if c.Usage[0].Billing == nil || !c.Usage[0].Billing.Partial || c.Usage[1].Billing != nil {
		t.Fatalf("缺价时混有未确认高速请求的模型不能按标准价外推：%+v", c.Usage)
	}
	scope.since = now - 2000
	if c := estimateCapacity(t.Context(), store, scope, samples); c.Status != "insufficient" {
		t.Fatalf("不能跨断采：%+v", c)
	}
	scope.since = now - 90000
	delete(scope.models, "image")
	if c := estimateCapacity(t.Context(), store, scope, samples); c.Reason != "mixed" {
		t.Fatalf("未知模型不得整池摊派：%+v", c)
	}
}

func TestUsageAccountingSeparatesFailures(t *testing.T) {
	u := sumCPAUsage([]metrics.QuotaRequest{{Model: "text", Success: true, Count: 185, Prompt: 16908213, Completion: 25491, CacheRead: 15995574}, {Model: "image", Success: true, Count: 2, Prompt: 100}, {Model: "text", Count: 1, Incomplete: true}, {Model: "text", Count: 1, Prompt: 3}})
	if u.Requests != 189 || u.MissingRequests != 1 || u.Failed != 2 || u.Usage[0].Requests != 185 || !u.Usage[2].Incomplete || !u.Usage[3].Failed || u.Usage[3].Incomplete {
		t.Fatalf("计价分组错误: %+v", u)
	}
}

func TestCapacityStartsAfterIncompleteAttempt(t *testing.T) {
	store, err := metrics.Open(filepath.Join(t.TempDir(), "quota.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Now().Unix()
	scope := quotaScope{account: "a", since: now - 1200, until: now, windowKey: "codex/primary", minutes: 300, models: map[string]cpaModelQuota{
		"text": {Windows: []cpaQuotaWindow{{Key: "codex/primary", WindowMinutes: 300}}},
	}}
	var batch []metrics.CPAExecution
	for i, offset := range []int64{850, 590, 310, 60} {
		r := metrics.QuotaRequest{At: now - offset, Model: "text", Success: true, Prompt: 100}
		if i == 0 {
			r = metrics.QuotaRequest{At: r.At, Incomplete: true}
		}
		batch = append(batch, metrics.CPAExecution{Account: "a", Execution: strconv.Itoa(i), QuotaRequest: r})
	}
	if _, err := store.RecordCPAUsage(t.Context(), "inst", batch); err != nil {
		t.Fatal(err)
	}
	var samples []metrics.QuotaSample
	for i, remaining := range []float64{1, .9, .88, .87} {
		samples = append(samples, metrics.QuotaSample{Key: "5h", At: now - 900 + 300*int64(i), Remaining: remaining, Reset: now + 900, Attributable: true})
	}
	c := estimateCapacity(t.Context(), store, scope, samples)
	if !c.Provisional || c.TotalTokens != 10000 || c.Samples != 3 || c.Span != 600 {
		t.Fatalf("异常前后不能混算: %+v", c)
	}
}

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
