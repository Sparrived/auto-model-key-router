package metrics

import (
	"context"
	"database/sql"
	"sort"
	"time"

	"github.com/Sparrived/auto-model-key-router/internal/canonical"
	"github.com/Sparrived/auto-model-key-router/internal/pricing"
)

// 只在读取统计时取一次不可变快照；价格刷新不阻塞推理，也不重写历史指标。
func (s *Store) SetPricing(c *pricing.Catalog) { s.prices.Store(c) }
func (s *Store) billingIndex() pricing.Index   { return s.prices.Load().Index() }

func chargeValue(c pricing.Charge) *canonical.Value {
	return canonical.NewObjectOf(
		canonical.ObjectPair{Key: "input", Value: canonical.NewFloat(c.Input)}, canonical.ObjectPair{Key: "output", Value: canonical.NewFloat(c.Output)},
		canonical.ObjectPair{Key: "cache_read", Value: canonical.NewFloat(c.CacheRead)}, canonical.ObjectPair{Key: "cache_write", Value: canonical.NewFloat(c.CacheWrite)},
		canonical.ObjectPair{Key: "requests", Value: canonical.NewIntValue(c.Requests)}, canonical.ObjectPair{Key: "priced_requests", Value: canonical.NewIntValue(c.PricedRequests)},
		canonical.ObjectPair{Key: "priced_tokens", Value: canonical.NewIntValue(c.PricedTokens)}, canonical.ObjectPair{Key: "partial", Value: canonical.NewBool(c.Partial)})
}

func attachRequestBilling(item *canonical.Value, prices pricing.Index) {
	if len(prices) == 0 {
		return
	}
	v := UsageStats{
		PromptTokens: intValue(item.Lookup("prompt_tokens")), CompletionTokens: intValue(item.Lookup("completion_tokens")),
		TotalTokens: intValue(item.Lookup("total_tokens")), CachedTokens: intValue(item.Lookup("cached_tokens")),
		CacheReadInputTokens: intValue(item.Lookup("cache_read_input_tokens")), CacheCreationInputTokens: intValue(item.Lookup("cache_creation_input_tokens")),
	}
	part := requestCharge(prices, item.Lookup("upstream_model_id").StringValue(), item.Lookup("created_at").StringValue(), v, billingFromUsage(item))
	item.SetKey("billing", chargeValue(part))
}

func (r QuotaRequest) charge(prices pricing.Index) pricing.Charge {
	d := pricing.Details(r.Billing)
	if r.Success && r.ImageCount != nil {
		d.Images = r.ImageCount
	}
	u := pricing.Usage{At: time.Unix(r.At, 0), Details: d}
	if !r.Incomplete {
		u.Prompt, u.Completion, u.Read, u.Write = r.Prompt, r.Completion, r.CacheRead, r.CacheWrite
	}
	return prices.Charge(r.Model, u)
}

func (s *Store) PriceRequests(rows []QuotaRequest) {
	prices := s.billingIndex()
	for i := range rows {
		// 容量校准按模型合并后将失去档位。特殊档位缺价时必须保留未计价标记，
		// 否则前端可能用缓存的标准价反推整个窗口的金额。
		if len(prices) == 0 && pricing.Details(rows[i].Billing).AllowsStandardRate() {
			continue
		}
		c := rows[i].charge(prices)
		rows[i].Billed = &c
	}
}

// 一次流式扫描同时生成当日和当月读数，只有同一模型及相同完整性状态的金额才合并。
func (s *Store) CPAUsagePeriods(ctx context.Context, instance string, month, day, end int64) (map[string][]QuotaRequest, map[string][]QuotaRequest, error) {
	prices := s.billingIndex()
	if len(prices) == 0 {
		today, err := s.CPAUsageTotals(ctx, instance, day, end)
		if err != nil {
			return nil, nil, err
		}
		all, err := s.CPAUsageTotals(ctx, instance, month, end)
		return today, all, err
	}
	rows, err := s.readDB.QueryContext(ctx, `SELECT account,at,model,success,incomplete,prompt,completion,cache_read,cache_write,image_request,image_count,billing_details FROM cpa_usage WHERE instance=? AND at>? AND at<=? AND at>=? ORDER BY at`, instance, month, end, nowBeijing().Add(-cpaRetention).Unix())
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	type group struct {
		account, model                    string
		success, incomplete, image, known bool
		requested, effective, response    string
	}
	type totals map[group]*QuotaRequest
	today, all := totals{}, totals{}
	add := func(m totals, k group, r QuotaRequest, c pricing.Charge) {
		v := m[k]
		if v == nil {
			v = &QuotaRequest{Model: k.model, Success: k.success, Incomplete: k.incomplete, ImageRequest: k.image, Billed: &pricing.Charge{}}
			v.Billing = BillingDetails{RequestedServiceTier: k.requested, EffectiveServiceTier: k.effective, ServiceTier: k.response}
			m[k] = v
		}
		v.Count++
		v.Prompt += r.Prompt
		v.Completion += r.Completion
		v.CacheRead += r.CacheRead
		v.CacheWrite += r.CacheWrite
		if r.ImageCount != nil {
			if v.ImageCount == nil {
				v.ImageCount = new(int64)
			}
			*v.ImageCount += *r.ImageCount
		}
		v.Billed.Add(c)
	}
	for rows.Next() {
		var account string
		var r QuotaRequest
		if err := rows.Scan(&account, &r.At, &r.Model, &r.Success, &r.Incomplete, &r.Prompt, &r.Completion, &r.CacheRead, &r.CacheWrite, &r.ImageRequest, &r.ImageCount, &r.Billing); err != nil {
			return nil, nil, err
		}
		k := group{account, r.Model, r.Success, r.Incomplete, r.ImageRequest, r.ImageCount != nil,
			r.Billing.RequestedServiceTier, r.Billing.EffectiveServiceTier, r.Billing.ServiceTier}
		c := r.charge(prices)
		add(all, k, r, c)
		if r.At > day {
			add(today, k, r, c)
		}
	}
	collect := func(m totals) map[string][]QuotaRequest {
		result := make(map[string][]QuotaRequest)
		for k, r := range m {
			result[k.account] = append(result[k.account], *r)
		}
		for _, list := range result {
			sort.Slice(list, func(i, j int) bool {
				a, b := list[i], list[j]
				if a.Model != b.Model {
					return a.Model < b.Model
				}
				if a.Success != b.Success {
					return a.Success
				}
				if a.Incomplete != b.Incomplete {
					return !a.Incomplete
				}
				if a.ImageRequest != b.ImageRequest {
					return a.ImageRequest
				}
				if a.Billing.RequestedServiceTier != b.Billing.RequestedServiceTier {
					return a.Billing.RequestedServiceTier < b.Billing.RequestedServiceTier
				}
				if a.Billing.EffectiveServiceTier != b.Billing.EffectiveServiceTier {
					return a.Billing.EffectiveServiceTier < b.Billing.EffectiveServiceTier
				}
				if a.Billing.ServiceTier != b.Billing.ServiceTier {
					return a.Billing.ServiceTier < b.Billing.ServiceTier
				}
				return a.ImageCount != nil && b.ImageCount == nil
			})
		}
		return result
	}
	return collect(today), collect(all), rows.Err()
}

type charges map[breakdownCell]pricing.Charge

func (b charges) attach(group *canonical.Value, key breakdownKey, buckets []seriesBucket) {
	if b == nil {
		return
	}
	var total pricing.Charge
	series := canonical.NewArray()
	for _, bucket := range buckets {
		c := b[breakdownCell{Key: key, Epoch: bucket.Epoch}]
		total.Add(c)
		if c.Requests == 0 {
			series.Arr = append(series.Arr, canonical.NewNull())
		} else {
			series.Arr = append(series.Arr, chargeValue(c))
		}
	}
	group.Lookup("stats").SetKey("billing", chargeValue(total))
	group.Lookup("series").SetKey("billing", series)
}

// 聚合维度保留原来的时间网格和筛选条件，但绝不能用一整桶的输入量选阶梯。
func (s *Store) scanPricedBreakdown(prices pricing.Index, dims Dimensions, first, seconds int64, now time.Time, totals map[breakdownKey]*UsageStats, cells map[breakdownCell]*UsageStats, bills charges) error {
	start, end := formatISO(fromUnix(first)), formatISO(now)
	where, args := queryFilter{Dimensions: dims}.metricFilter(&start, &end).sql()
	params := []any{int64(BucketAnchorEpoch), seconds, seconds, int64(BucketAnchorEpoch)}
	rows, err := s.db().Query(`SELECT provider_id,upstream_model_id,`+bucketSQL+`,created_at,status_code,success,retried,prompt_tokens,completion_tokens,total_tokens,cached_tokens,cache_read_input_tokens,cache_creation_input_tokens,duration_ms,first_token_ms,rb.billing_details FROM request_metrics LEFT JOIN request_billing rb ON rb.request_id=request_metrics.id`+where, append(params, args...)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var key breakdownKey
		var epoch, status sql.NullInt64
		var at string
		var d BillingDetails
		v := UsageStats{Requests: 1}
		if err := rows.Scan(&key[0], &key[1], &epoch, &at, &status, &v.Successes, &v.Retries, &v.PromptTokens, &v.CompletionTokens, &v.TotalTokens, &v.CachedTokens, &v.CacheReadInputTokens, &v.CacheCreationInputTokens, &v.TotalDurationMS, &v.TotalFirstTokenMS, &d); err != nil {
			return err
		}
		if !epoch.Valid || epoch.Int64 < first || (epoch.Int64-first)%seconds != 0 {
			continue
		}
		v.Failures = 1 - v.Successes
		v.MinDurationMS = &v.TotalDurationMS
		v.MaxDurationMS = v.TotalDurationMS
		v.MinFirstTokenMS = &v.TotalFirstTokenMS
		v.MaxFirstTokenMS = v.TotalFirstTokenMS
		cell := breakdownCell{Key: key, Epoch: epoch.Int64}
		foldKeyUsage(totals, key, &v, status)
		foldKeyUsage(cells, cell, &v, status)
		c := bills[cell]
		c.Add(requestCharge(prices, key[1].String, at, v, d))
		bills[cell] = c
	}
	return rows.Err()
}

func requestCharge(prices pricing.Index, model, at string, v UsageStats, d BillingDetails) pricing.Charge {
	stamp, _ := time.Parse(time.RFC3339Nano, at)
	read := v.CacheReadInputTokens
	if read == 0 {
		read = v.CachedTokens
	}
	return prices.Charge(model, pricing.Usage{At: stamp, Prompt: v.PromptTokens, Completion: v.CompletionTokens, Total: v.TotalTokens, Read: read, Write: v.CacheCreationInputTokens, Details: pricing.Details(d)})
}

func (s *Store) attachAccessBilling(prices pricing.Index, groups *canonical.Value, since, until *string, id string) error {
	where, args := accessKeyWindow(since, until, id)
	rows, err := s.db().Query(`SELECT m.upstream_model_id,m.created_at,m.prompt_tokens,m.completion_tokens,m.total_tokens,m.cached_tokens,m.cache_read_input_tokens,m.cache_creation_input_tokens,rb.billing_details
	 FROM request_metrics m JOIN request_access_key a ON a.request_id=m.id LEFT JOIN request_billing rb ON rb.request_id=m.id`+where, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	bills := map[string]pricing.Charge{}
	for rows.Next() {
		var model sql.NullString
		var at string
		var d BillingDetails
		var v UsageStats
		if err := rows.Scan(&model, &at, &v.PromptTokens, &v.CompletionTokens, &v.TotalTokens, &v.CachedTokens, &v.CacheReadInputTokens, &v.CacheCreationInputTokens, &d); err != nil {
			return err
		}
		if !model.Valid {
			continue
		}
		c := bills[model.String]
		c.Add(requestCharge(prices, model.String, at, v, d))
		bills[model.String] = c
	}
	for model, c := range bills {
		groups.Lookup(model).SetKey("billing", chargeValue(c))
	}
	return rows.Err()
}
