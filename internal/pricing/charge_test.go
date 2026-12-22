package pricing

import (
	"math"
	"testing"
	"time"
)

func TestChargePerExecution(t *testing.T) {
	short, long := .4, .8
	idx := Index{"gpt-6.3-astra": {Vendor: "openai", Input: 8, Output: 40, CacheRead: &short, Tiers: []Tier{{Above: 272000, Input: 16, Output: 60, CacheRead: &long}}},
		"grok-4.7":       {Vendor: "xai", Input: 2, Output: 6, Tiers: []Tier{{Above: 200000, Inclusive: true, Input: 4, Output: 12}}},
		"deepseek-flash": {Input: .3, Output: 1.2, OffPeak: &Tier{Input: .15, Output: .6, Windows: []TimeWindow{{Weekdays: []int{1}, StartMinute: 0, EndMinute: 60}}}},
	}
	for _, tc := range []struct {
		model        string
		prompt, read int64
		hour         int
		want         float64
	}{
		{"gpt-6.3-astra", 272000, 0, 0, 2.176}, {"gpt-6.3-astra", 272001, 270000, 0, .248016},
		{"grok-4.7", 199999, 0, 0, .399998}, {"grok-4.7", 200000, 0, 0, .8},
		{"cn:deepseek-v4.1-flash", 1000000, 0, 0, .15}, {"cn:deepseek-v4.1-flash", 1000000, 0, 1, .30},
	} {
		c := idx.Charge(tc.model, Usage{Prompt: tc.prompt, Read: tc.read, At: time.Date(2026, 12, 21, tc.hour, 0, 0, 0, time.UTC)})
		if c.Partial || math.Abs(c.Input+c.CacheRead-tc.want) > 1e-10 {
			t.Errorf("%+v: %+v", tc, c)
		}
	}
	if c := idx.Charge("gpt-6.3-astra", Usage{Prompt: 1, Details: Details{ServiceTier: "batch"}}); !c.Partial || c.PricedRequests != 0 {
		t.Fatal("没有服务档价格时不能按普通价计", c)
	}
}

func TestImageAndVideoCharge(t *testing.T) {
	f := func(n float64) *float64 { return &n }
	n := func(v int64) *int64 { return &v }
	idx := Index{"image": {Input: 5, CacheRead: f(1.25), ImageInput: f(8), ImageCacheRead: f(2), ImageOutput: f(30)}, "video": {PerInputImage: f(.01), VideoSeconds: map[string]float64{"720p": .03}}, "flat": {PerImage: f(.04)}}
	c := idx.Charge("image", Usage{Prompt: 1000000, Read: 300000, Completion: 200000, Details: Details{ImageInput: n(400000), ImageCached: n(100000), ImageOutput: n(200000)}})
	if c.Partial || c.Input != 4.4 || c.CacheRead != .45 || c.Output != 6 {
		t.Fatal(c)
	}
	if c := idx.Charge("image", Usage{Prompt: 1000000, Completion: 200000}); !c.Partial || c.Input != 5 || c.Output != 6 || c.PricedRequests != 0 {
		t.Fatal("缺少输入分类必须标记下限", c)
	}
	if c := idx.Charge("video", Usage{Details: Details{VideoSeconds: f(8), Resolution: "720p", InputImages: n(1)}}); c.Input != .01 || c.Output != .24 || c.Partial {
		t.Fatal(c)
	}
	if c := idx.Charge("flat", Usage{Details: Details{Images: n(3)}}); c.Output != .12 || c.Partial {
		t.Fatal(c)
	}
}
