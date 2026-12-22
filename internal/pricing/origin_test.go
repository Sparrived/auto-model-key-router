package pricing

import (
	"encoding/json"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/Sparrived/auto-model-key-router/internal/canonical"
)

const liteFixture = `{
  "gpt-6.3-astra":{"litellm_provider":"openai","input_cost_per_token":8e-6,"output_cost_per_token":4e-5,
    "cache_read_input_token_cost":4e-7,"input_cost_per_token_above_272k_tokens":16e-6,"output_cost_per_token_above_272k_tokens":6e-5,
    "input_cost_per_token_priority":16e-6,"output_cost_per_token_priority":8e-5,
    "input_cost_per_token_above_272k_tokens_priority":32e-6,"output_cost_per_token_above_272k_tokens_priority":12e-5},
  "xai/grok-4.7":{"litellm_provider":"xai","input_cost_per_token":2e-6,"output_cost_per_token":6e-6,
    "input_cost_per_token_above_200k_tokens":4e-6,"output_cost_per_token_above_200k_tokens":12e-6},
  "gpt-image-2.6-sunburst":{"litellm_provider":"openai","mode":"image_generation","input_cost_per_token":5e-6,
    "cache_read_input_token_cost":1.25e-6,"input_cost_per_image_token":8e-6,"cache_read_input_image_token_cost":2e-6,
    "output_cost_per_image_token":3e-5,"input_cost_per_token_batches":2.5e-6,"output_cost_per_image_token_batches":15e-6,
    "source":"https://developers.openai.com/api/docs/pricing"},
  "deepseek/deepseek-flash":{"litellm_provider":"deepseek","input_cost_per_token":3e-7,"output_cost_per_token":1.2e-6,
    "off_peak_pricing":{"input_cost_per_token":1.5e-7,"output_cost_per_token":6e-7,"cache_read_input_token_cost":3e-9,
      "windows":[{"hours_utc":["00:00-01:00","04:00-06:00","10:00-00:00"],"weekdays":[1,2,3,4,5]},{"hours_utc":"00:00-00:00","weekdays":[6,7]}]}},
  "xai/grok-imagine-video-1.5-lite":{"litellm_provider":"xai","mode":"video_generation","input_cost_per_image":0.01,"output_cost_per_second_720p":0.03},
  "dashscope/qwen-image-2.0":{"litellm_provider":"dashscope","mode":"image_generation","output_cost_per_image":0.035},
  "xai/grok-imagine-image":{"litellm_provider":"xai","mode":"image_generation","input_cost_per_image":0.02},
  "dashscope/deepseek-v4.1-flash":{"litellm_provider":"dashscope","input_cost_per_token":1e-8,"output_cost_per_token":1e-8},
  "azure/gpt-6.3-astra":{"litellm_provider":"openai","input_cost_per_token":1e-9,"output_cost_per_token":1e-9},
  "gpt-image-price-unknown":{"litellm_provider":"openai","input_cost_per_token":1e-9,"output_cost_per_token":1e-9},
  "gpt-invalid":{"litellm_provider":"openai","input_cost_per_token":-1,"output_cost_per_token":1}
}`

func TestOriginRates(t *testing.T) {
	parsed, err := canonical.ParseString(liteFixture)
	if err != nil {
		t.Fatal(err)
	}
	idx := BuildLiteLLM(parsed)
	if len(idx) != 6 {
		t.Fatal("不能采纳转售、模态歧义或非法价格", idx)
	}
	if _, ok := idx.Lookup("azure/gpt-6.3-astra"); ok {
		t.Fatal("不能按末段匹配任意厂商前缀")
	}
	a, _ := idx.Lookup("openai/GPT-6.3-Astra")
	if a.Input != 8 || a.Output != 40 || a.CacheRead == nil || math.Abs(*a.CacheRead-.4) > 1e-9 || len(a.Tiers) != 1 || a.Tiers[0].Above != 272000 || a.Tiers[0].Inclusive || a.Priority == nil || len(a.Priority.Tiers) != 1 || a.Priority.Tiers[0].Input != 32 {
		t.Fatalf("标准价和优先阶梯应独立：%+v", a)
	}
	g, _ := idx.Lookup("xai/grok-4.7")
	if len(g.Tiers) != 1 || !g.Tiers[0].Inclusive || g.Tiers[0].Above != 200000 {
		t.Fatal(g)
	}
	s, _ := idx.Lookup("gpt-image-2.6-sunburst")
	if s.Source != "litellm" || s.Vendor != "openai" || s.SourceURL != "https://developers.openai.com/api/docs/pricing" || s.Output != 0 || s.Input != 5 || *s.CacheRead != 1.25 || *s.ImageCacheRead != 2 || *s.ImageInput != 8 || *s.ImageOutput != 30 || *s.Batch.ImageOutput != 15 {
		t.Fatal(s)
	}
	f, _ := idx.Lookup("cn:deepseek-v4.1-flash")
	if f.OffPeak == nil || len(f.OffPeak.Windows) != 4 || f.OffPeak.Windows[2].StartMinute != 600 || f.OffPeak.Windows[3].EndMinute != 1440 || f.OffPeak.Windows[3].Weekdays[1] != 7 {
		t.Fatal(f)
	}
	v, _ := idx.Lookup("grok-imagine-video-1.5-lite")
	q, _ := idx.Lookup("qwen-image-2.0")
	if v.VideoSeconds["720p"] != 0.03 || *v.PerInputImage != 0.01 || *q.PerImage != 0.035 {
		t.Fatal(v, q)
	}
}

func TestDualRefresh(t *testing.T) {
	const dev = `{"openai":{"models":{"gpt-6.3-astra":{"cost":{"input":1,"output":2}}}},"minimax":{"models":{"MiniMax-M4":{"cost":{"input":0.8,"output":3.1,"tiers":[{"tier":{"type":"context","size":512000},"input":2,"output":6}]}}}}}`
	models := &fakeFetcher{result: []FetchResult{{Body: []byte(dev), ETag: "dev"}, {NotModified: true}}}
	lite := &fakeFetcher{result: []FetchResult{{Body: []byte(liteFixture), ETag: "lite"}, {}, {NotModified: true}}, errs: []error{nil, errors.New("断网"), nil}}
	c := NewDual(models.fetch, lite.fetch)
	now := time.Now()
	c.now = func() time.Time { return now }
	if err := c.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	before := c.Index()
	m, ok := before.Lookup("cn:minimax-m4")
	if !ok || m.Source != "models.dev" || len(m.Tiers) != 1 || m.Tiers[0].Above != 512000 {
		t.Fatal(m)
	}
	if err := c.Refresh(t.Context()); err == nil {
		t.Fatal("主源失效没有告警")
	}
	if before["gpt-6.3-astra"].Input != 8 || c.Index()["gpt-6.3-astra"].Input != 8 {
		t.Fatal("不应降级为次源报价或更改已发布快照")
	}
	now = now.Add(c.retry)
	if err := c.refreshOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(models.calls) != 2 || len(lite.calls) != 3 || models.calls[1] != "dev" || lite.calls[1] != "lite" || lite.calls[2] != "lite" {
		t.Fatal(models.calls, lite.calls)
	}
	var doc struct {
		Models Index
		Error  *string
	}
	body, _ := c.Payload()
	if err := json.Unmarshal(body, &doc); err != nil || doc.Error != nil || len(doc.Models) != 7 || doc.Models["gpt-6.3-astra"].Priority == nil {
		t.Fatalf("归一化载荷或 304 后告警清除失败: %v %+v", err, doc)
	}
}
