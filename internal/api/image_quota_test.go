package api

import (
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/Sparrived/auto-model-key-router/internal/metrics"
)

func TestIndependentImageQuota(t *testing.T) {
	store, err := metrics.Open(filepath.Join(t.TempDir(), "images.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Now().Unix()
	const image = "gpt-image-2.6-sunburst"
	const text = "gpt-6.3-astra"
	const key = "codex/primary"
	model := func(minutes int, left float64, ts int64) cpaModelQuota {
		return cpaModelQuota{ObservedAt: time.Unix(ts, 0).UTC().Format(time.RFC3339), Windows: []cpaQuotaWindow{{Key: key, Window: "primary", Source: "passive", WindowMinutes: minutes, Remaining: left, ResetAt: time.Unix(now+3600, 0).UTC().Format(time.RFC3339)}}}
	}
	models := map[string]cpaModelQuota{image: model(1440, .8, now), text: model(300, .4, now-20), "gpt-other": model(300, .5, now-40)}
	a := cpaAccount{Provider: "codex", ModelQuotas: models, Windows: append([]cpaQuotaWindow(nil), models[image].Windows...), quotaObservedAt: models[image].ObservedAt}
	display := displayQuotaWindows(a)
	if len(display) != 2 || display[0].Resource != "text" || display[0].Remaining != .4 || display[1].Resource != "image" || len(a.Windows) != 1 {
		t.Fatalf("展示应合并同档最新读数且不扩展冻结窗口: %+v", display)
	}
	var batch []metrics.CPAExecution
	for i, n := range []int64{1, 4, 6, 5} {
		r := metrics.QuotaRequest{At: now - 900 + int64(i)*300, Model: image, ImageRequest: true, ImageCount: &n, Success: true}
		if i == 3 {
			r.Model = text
			r.ImageRequest = false
			r.ImageCount = nil
		}
		batch = append(batch, metrics.CPAExecution{Account: "a", Execution: strconv.Itoa(i), QuotaRequest: r})
	}
	if _, err := store.RecordCPAUsage(t.Context(), "instance", batch); err != nil {
		t.Fatal(err)
	}
	var samples []metrics.QuotaSample
	for i, left := range []float64{1, .92, .80} {
		samples = append(samples, metrics.QuotaSample{Key: "img", At: now - 900 + int64(i)*300, Reset: now + 3600, Attributable: true, Remaining: left})
	}
	scope := quotaScope{account: "a", since: now - 2000, until: now, windowKey: key, minutes: 1440, models: models}
	for i := 1; i <= 5; i++ {
		prev := samples[2]
		prev.At -= int64(i) * 86400
		prev.Reset -= int64(i) * 86400
		if err := store.RecordImageCycle(t.Context(), prev, .2, 10); err != nil {
			t.Fatal(err)
		}
	}
	q := imageQuotaForWindow(t.Context(), store, scope, samples, now)
	if q.Images == nil || *q.Images != 11 || q.Requests != 3 || !q.Partial || q.Total != 50 || q.Remaining == nil || *q.Remaining != 40 || !closeTo(q.PerImage, .02) || !closeTo(q.Historical, .02) || q.Confidence != "high" {
		t.Fatalf("以实际成图校准，首点不参与降幅：%+v", q)
	}
	if c := imageQuotaForWindow(t.Context(), store, scope, samples, now+600); c.Remaining != nil {
		t.Fatal("陈旧读数不外推")
	}
	unknown := batch[1]
	unknown.Execution = "missing"
	unknown.ImageCount = nil
	if _, err := store.RecordCPAUsage(t.Context(), "instance", []metrics.CPAExecution{unknown}); err != nil {
		t.Fatal(err)
	}
	if c := imageQuotaForWindow(t.Context(), store, scope, samples, now); c.Unknown != 1 || c.Remaining != nil {
		t.Fatalf("缺张数不外推: %+v", c)
	}
	newer := batch[0]
	newer.Execution = "later"
	newer.At = now - 10
	if _, err := store.RecordCPAUsage(t.Context(), "instance", []metrics.CPAExecution{newer}); err != nil {
		t.Fatal(err)
	}
	if c := imageQuotaForWindow(t.Context(), store, scope, samples, now); c.Requests != 5 || c.Remaining != nil || c.Reason != "已有新的生图执行，等待额度更新" {
		t.Fatalf("不能用新图片和旧余额推算: %+v", c)
	}
}

func TestImageUsageUnknownIsNotOne(t *testing.T) {
	n := int64(6)
	u := sumCPAUsage([]metrics.QuotaRequest{{Model: "gpt-image-2", Count: 3, Success: true}, {ImageRequest: true, ImageCount: &n, Count: 2, Success: true}, {Model: "grok-imagine-video-1.5-lite", Count: 4, Success: true}, {Model: "grok-imagine-image", Count: 1}})
	if u.ImageRequests != 6 || u.Images == nil || *u.Images != 6 || u.UnknownImageRequests != 4 {
		t.Fatalf("不能把请求当图片或把视频计入图片：%+v", u)
	}
}
