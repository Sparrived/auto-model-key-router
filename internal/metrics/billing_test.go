package metrics

import (
	"math"
	"testing"
	"time"

	"github.com/Sparrived/auto-model-key-router/internal/canonical"
	"github.com/Sparrived/auto-model-key-router/internal/pricing"
)

func TestCPAServiceTierBilling(t *testing.T) {
	prices := pricing.Index{"gpt-5": {Input: 1, Priority: &pricing.Tier{Input: 2}}}
	for _, tc := range []struct {
		response string
		cost     float64
	}{{"default", 1}, {"priority", 2}, {"ultrafast", 0}, {"", 0}} {
		r := QuotaRequest{Model: "gpt-5", Prompt: 1000000, Success: true,
			Billing: BillingDetails{RequestedServiceTier: "standard", EffectiveServiceTier: "ultrafast", ServiceTier: tc.response}}
		if c := r.charge(prices); c.Input != tc.cost || c.Partial != (tc.cost == 0) || (c.PricedRequests == 0) != c.Partial {
			t.Errorf("上游档位 %q 不应按请求猜价: %+v", tc.response, c)
		}
	}
}

// 两次短请求合计已超过阈值，只有第三次请求应该按长上下文计价。
func TestBillingAcrossViews(t *testing.T) {
	store := tempStore(t)
	const body = `{"openai":{"id":"openai","models":{"gpt-6.3-astra":{"id":"gpt-6.3-astra","cost":{"input":8,"output":40,"tiers":[{"tier":{"type":"context","size":272000},"input":16,"output":60}]}}}}}`
	catalog := pricing.New(func(string, string, time.Duration) (pricing.FetchResult, error) {
		return pricing.FetchResult{Body: []byte(body)}, nil
	})
	if err := catalog.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	store.SetPricing(catalog)
	model, provider, status := "gpt-6.3-astra", "test", int64(200)
	now := nowBeijing().Truncate(time.Second)
	installClock(t, now)
	var batch []CPAExecution
	for i, n := range []int64{100000, 200000, 300000} {
		// 显示用的实发高速档位不应改写明细、汇总或访问密钥计价。
		if err := store.Record(RecordParams{ModelID: "local", UpstreamModelID: &model, ProviderID: &provider, StatusCode: &status, AccessKeyID: "one", Usage: keyUsagePrompt(n), WorkerTierReport: "fast;auto;priority;default"}); err != nil {
			t.Fatal(err)
		}
		batch = append(batch, CPAExecution{Execution: string(rune('a' + i)), Account: "a", QuotaRequest: QuotaRequest{At: now.Unix(), Model: model, Prompt: n, Success: true}})
	}
	if _, err := store.RecordCPAUsage(t.Context(), "i", batch); err != nil {
		t.Fatal(err)
	}
	if err := store.Record(RecordParams{ModelID: "other", StatusCode: &status, AccessKeyID: "two", Usage: keyUsagePrompt(400000)}); err != nil {
		t.Fatal(err)
	}
	check := func(b *canonical.Value, want float64) {
		t.Helper()
		price, ok := b.Lookup("input").AsFloat()
		if !ok || math.Abs(price-want) > 1e-8 || b.Lookup("partial").Truthy() {
			t.Fatalf("期望 $%v，实际 %s", want, canonical.Dumps(b))
		}
	}
	result := usageBreakdownValue(t, store, UsageBreakdownParams{GroupBy: "upstream_model", Limit: 1})
	group := result.Lookup("groups").Arr[0]
	check(group.Lookup("stats").Lookup("billing"), 7.2)
	if group.Lookup("stats").Lookup("requests").PyStr() != "3" || !result.Lookup("other").Lookup("stats").Lookup("billing").Lookup("partial").Truthy() {
		t.Fatal("未定价组丢失")
	}
	var sum float64
	for _, point := range group.Lookup("series").Lookup("billing").Arr {
		n, _ := point.Lookup("input").AsFloat()
		sum += n
	}
	if math.Abs(sum-7.2) > 1e-8 {
		t.Fatal(sum)
	}
	guest, err := store.AccessKeyUsage(AccessKeyUsageParams{AccessKeyID: "one"})
	if err != nil {
		t.Fatal(err)
	}
	check(guest.Lookup("dimensions").Lookup("upstream_model_id").Lookup(model).Lookup("billing"), 7.2)
	items := historyItems(t, store, RequestHistoryParams{})
	if items[1].Lookup("billing_details").Lookup("codex_tier").Lookup("effective_service_tier").StringValue() != "priority" {
		t.Fatal("实发档位未独立保留在请求明细")
	}
	check(items[1].Lookup("billing"), 4.8)
	today, month, err := store.CPAUsagePeriods(t.Context(), "i", now.Unix()-60, now.Unix()-15, now.Unix())
	if err != nil {
		t.Fatal(err)
	}
	for _, list := range [][]QuotaRequest{today["a"], month["a"]} {
		if len(list) != 1 || list[0].Billed == nil || math.Abs(list[0].Billed.Input-7.2) > 1e-8 {
			t.Fatal("账号合并错误", list)
		}
	}
}
