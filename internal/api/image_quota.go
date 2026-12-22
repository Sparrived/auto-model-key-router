package api

import (
	"context"
	"math"
	"sort"
	"strings"

	"github.com/Sparrived/auto-model-key-router/internal/metrics"
	"github.com/Sparrived/auto-model-key-router/internal/modelkind"
	"github.com/Sparrived/auto-model-key-router/internal/quota"
)

var resourceRules = modelkind.DefaultRules()

func resourceKind(name string) modelkind.Kind {
	if id := modelkind.NormalizeID(name); strings.HasPrefix(id, "grok-imagine") && !strings.Contains(id, "video") {
		return modelkind.KindImage
	}
	return modelkind.Resolve(name, nil, resourceRules).Primary()
}

func isImageModel(name string) bool { return resourceKind(name) == modelkind.KindImage }

type imageQuota struct {
	Requests   int     `json:"requests"`
	Images     *int64  `json:"images,omitempty"`
	Unknown    int     `json:"unknown_requests,omitempty"`
	Partial    bool    `json:"partial,omitempty"`
	Total      int64   `json:"total_images,omitempty"`
	Remaining  *int64  `json:"remaining_images,omitempty"`
	PerImage   float64 `json:"per_image,omitempty"`
	Historical float64 `json:"historical_per_image,omitempty"`
	Cycles     int     `json:"cycles,omitempty"`
	Confidence string  `json:"confidence,omitempty"`
	Reason     string  `json:"reason,omitempty"`
}

// 不能仅凭 1440 分钟断定生图。以逐模型信号辨认资源；同档混合时不推算专属张数。
func markQuotaResources(a cpaAccount) {
	type pool struct {
		key     string
		minutes int
	}
	kinds := map[pool]string{}
	for model, q := range a.ModelQuotas {
		kind := string(resourceKind(model))
		if kind != "image" && kind != "text" {
			kind = ""
		}
		for _, w := range q.Windows {
			if !strings.HasPrefix(w.Key, "codex/") || w.WindowMinutes <= 0 {
				continue
			}
			k := pool{w.Key, w.WindowMinutes}
			if prev, ok := kinds[k]; ok && prev != kind {
				kinds[k] = ""
			} else {
				kinds[k] = kind
			}
		}
	}
	mark := func(list []cpaQuotaWindow, at string) {
		for i, w := range list {
			list[i].Resource = kinds[pool{w.Key, w.WindowMinutes}]
			list[i].ObservedAt = at
		}
	}
	mark(a.Windows, a.quotaObservedAt)
	for _, q := range a.ModelQuotas {
		mark(q.Windows, q.ObservedAt)
	}
}

// 同一账号可能最后一次调用为生图，不能因此隐藏上一次文本读数；也不能把模型副本重复汇总。
func displayQuotaWindows(a cpaAccount) []cpaQuotaWindow {
	if len(a.ModelQuotas) == 0 {
		return nil
	}
	markQuotaResources(a)
	out := append([]cpaQuotaWindow(nil), a.Windows...)
	for _, q := range a.ModelQuotas {
		for _, w := range q.Windows {
			if w.Resource == "" || q.ObservedAt == "" {
				continue
			}
			found := false
			for i, old := range out {
				if old.Key != w.Key || old.WindowMinutes != w.WindowMinutes {
					continue
				}
				if quota.ParseResetText(w.ObservedAt).After(quota.ParseResetText(old.ObservedAt)) {
					out[i] = w
				}
				found = true
				break
			}
			if !found {
				out = append(out, w)
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Resource != b.Resource {
			return a.Resource > b.Resource
		}
		if a.Resource == "" {
			return false
		}
		if a.WindowMinutes != b.WindowMinutes {
			return a.WindowMinutes < b.WindowMinutes
		}
		return a.Key < b.Key
	})
	return out
}

func imageQuotaForWindow(ctx context.Context, store *metrics.Store, scope quotaScope, samples []metrics.QuotaSample, now int64) *imageQuota {
	p := samples[len(samples)-1]
	q := &imageQuota{Partial: true}
	rates, historyErr := store.ImageCycleRates(ctx, p)
	if historyErr == nil && len(rates) > 0 {
		q.Cycles = len(rates)
		for _, v := range rates {
			q.Historical += v
		}
		q.Historical /= float64(q.Cycles)
	}
	if !p.Attributable || scope.account == "" || scope.since <= 0 || scope.until <= 0 {
		q.Reason = "等待逐账号用量采集"
		return q
	}
	if scope.minutes <= 0 || scope.minutes > 35*1440 || p.Reset <= now || p.Reset <= p.At {
		q.Reason = "没有有效的生图重置时间"
		return q
	}
	start := p.Reset - int64(scope.minutes)*60
	if start > p.At {
		q.Reason = "等待用量覆盖当前读数"
		return q
	}
	// 周期计数截至采集水位；推算只使用截至快照的事件，不能把尚未反映到额度的成图计入降幅。
	rows, err := store.CPAUsage(ctx, scope.account, start-1, min(scope.until, now))
	if err != nil {
		q.Reason = "无法读取完整周期用量"
		return q
	}
	q.Partial = scope.since > start || p.At > scope.until
	var events []metrics.QuotaRequest
	imageModels := map[string]bool{}
	for _, r := range rows {
		image, known := imageModels[r.Model]
		if !known {
			image = isImageModel(r.Model)
			imageModels[r.Model] = image
		}
		if !r.ImageRequest && r.ImageCount == nil && !image {
			continue
		}
		matches, knownPool := scope.modelPool(r.Model)
		if !knownPool {
			q.Partial = true
			q.Reason = "生图请求无法匹配额度池"
			continue
		}
		if !matches {
			continue
		}
		q.Requests++
		if !r.Success || r.ImageCount == nil {
			q.Unknown++
		} else {
			if q.Images == nil {
				q.Images = new(int64)
			}
			*q.Images += *r.ImageCount
		}
		if r.At <= p.At {
			events = append(events, r)
		} else {
			q.Reason = "已有新的生图执行，等待额度更新"
		}
	}
	if q.Reason != "" {
		return q
	}
	if p.At > scope.until || p.At < scope.since {
		q.Reason = "等待用量覆盖当前读数"
		return q
	}
	if now-p.At >= quotaGapSeconds {
		q.Reason = "等待新的生图读数"
		return q
	}
	seg := segmentWithinGap(samples, max(start, scope.since), int64(scope.minutes)*60)
	for i := len(seg) - 1; i >= 0; i-- {
		if !seg[i].Attributable {
			seg = seg[i+1:]
			break
		}
	}
	// 首个快照之前的成图已体现在起始剩余比例中，不能重复加入降幅的分子。
	if len(seg) < 3 {
		q.Reason = "需至少 3 次同周期额度观测"
		return q
	}
	events = events[sort.Search(len(events), func(i int) bool { return events[i].At > seg[0].At }):]
	var count int64
	for _, r := range events {
		if r.ImageCount == nil || !r.Success || *r.ImageCount <= 0 {
			q.Reason = "观测段内有未确认的成图数量"
			return q
		}
		count += *r.ImageCount
	}
	drop := seg[0].Remaining - p.Remaining
	if len(events) < 2 || count < 3 || drop+1e-9 < .03 {
		q.Reason = "需至少 2 次成功执行、3 张成图及 3 个百分点降幅"
		return q
	}
	for i, j := 1, 0; i < len(seg); i++ {
		if seg[i].Remaining >= seg[i-1].Remaining {
			continue
		}
		for j < len(events) && events[j].At <= seg[i-1].At {
			j++
		}
		if j == len(events) || events[j].At > seg[i].At {
			q.Reason = "额度下降与成图记录不匹配"
			return q
		}
	}
	q.PerImage = drop / float64(count)
	q.Total = int64(math.Round(1 / q.PerImage))
	left := int64(math.Floor(p.Remaining/q.PerImage + 1e-9))
	q.Remaining = &left
	q.Confidence = "low"
	if drop+1e-9 >= .05 {
		_ = store.RecordImageCycle(ctx, p, drop, count)
		if historyErr == nil && math.Abs(q.PerImage-q.Historical) <= .2*q.Historical {
			stable := 0
			for _, rate := range rates {
				if math.Abs(rate-q.Historical) <= .2*q.Historical {
					stable++
				}
			}
			if q.Cycles >= 5 && stable*5 >= q.Cycles*4 {
				q.Confidence = "high"
			} else if q.Cycles >= 3 && stable*3 >= q.Cycles*2 {
				q.Confidence = "medium"
			}
		}
	}
	return q
}
