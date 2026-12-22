package pricing

import (
	"math"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Sparrived/auto-model-key-router/internal/canonical"
)

// 同时核对目录分组和模型家族。即使是原厂平台也会转售其他厂商模型。
var families = map[string][]string{
	"openai":     {"gpt-", "chatgpt-", "o1", "o3", "o4", "o5", "codex-", "text-embedding-", "dall-e-", "sora-"},
	"anthropic":  {"claude-"},
	"google":     {"gemini-", "imagen-", "veo-"},
	"xai":        {"grok-"},
	"deepseek":   {"deepseek-"},
	"minimax":    {"minimax-"},
	"zai":        {"glm-", "cogview-"},
	"moonshotai": {"kimi-", "moonshot-"},
	"alibaba":    {"qwen", "qwq-", "wan-"},
	"mistral":    {"mistral-", "ministral-", "codestral-", "pixtral-", "devstral-", "magistral-"},
	"cohere":     {"command-", "embed-"},
	"perplexity": {"sonar"},
}

func vendorName(provider string) string {
	switch provider {
	case "gemini":
		return "google"
	case "moonshot":
		return "moonshotai"
	case "dashscope", "qwen_ai_platform":
		return "alibaba"
	}
	return provider
}

func origin(provider, id string) (string, string, bool) {
	vendor := vendorName(provider)
	k := strings.ToLower(id)
	if prefix, name, qualified := strings.Cut(k, "/"); qualified {
		if vendorName(prefix) != vendor || strings.Contains(name, "/") {
			return "", "", false
		}
		k = name
	}
	for _, prefix := range families[vendor] {
		if strings.HasPrefix(k, prefix) {
			return k, vendor, true
		}
	}
	return "", "", false
}

func matchesID(obj *canonical.Value, id string) bool {
	value, exists := obj.LookupOK("id")
	return !exists || (value.IsString() && strings.EqualFold(value.Str, id))
}

func rate(obj *canonical.Value, key string, factor float64) *float64 {
	v := obj.Lookup(key)
	if !v.IsNumber() {
		return nil
	}
	x, ok := v.AsFloat()
	x *= factor
	if !ok || x < 0 || math.IsInf(x, 0) || math.IsNaN(x) {
		return nil
	}
	return &x
}

func devTier(cost *canonical.Value) *Tier {
	i, o := rate(cost, "input", 1), rate(cost, "output", 1)
	if i == nil || o == nil {
		return nil
	}
	return &Tier{Input: *i, Output: *o, CacheRead: rate(cost, "cache_read", 1), CacheWrite: rate(cost, "cache_write", 1)}
}

func modelsDevRate(vendor, key string, model *canonical.Value) (Entry, bool) {
	cost := model.Lookup("cost")
	base := devTier(cost)
	typ := model.Lookup("type").StringValue()
	if base == nil || typ == "image" || typ == "video" || typ == "audio" || specializedMedia(key) {
		return Entry{}, false
	}
	for _, modality := range model.Lookup("modalities").Lookup("output").Items() {
		switch modality.StringValue() {
		case "image", "video", "audio":
			return Entry{}, false
		}
	}
	e := Entry{Source: "models.dev", SourceURL: SourceURL, Vendor: vendor, Input: base.Input, Output: base.Output, CacheRead: base.CacheRead, CacheWrite: base.CacheWrite}
	for _, t := range cost.Lookup("tiers").Items() {
		threshold := t.Lookup("tier")
		if threshold.Lookup("type").StringValue() != "context" {
			continue
		}
		size := threshold.Lookup("size")
		n, err := strconv.ParseInt(size.StringValue(), 10, 64)
		tier := devTier(t)
		if !size.IsNumber() || err != nil || n <= 0 || tier == nil {
			return Entry{}, false
		}
		tier.Above = n
		tier.Inclusive = inclusive(vendor, key, n)
		e.Tiers = append(e.Tiers, *tier)
	}
	sortTiers(e.Tiers)
	return e, true
}

func inclusive(vendor, key string, n int64) bool {
	return vendor == "xai" && strings.HasPrefix(key, "grok-4.7") && n == 200000
}

// 旧目录有只给通用字段的媒体条目。无法辨认模态/计费单位时不能套文本费率。
func specializedMedia(key string) bool {
	for _, prefix := range []string{"gpt-image-", "grok-imagine-", "dall-e-", "sora-", "imagen-", "veo-", "qwen-image-", "cogview-"} {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	return false
}
func sortTiers(t []Tier) { sort.Slice(t, func(i, j int) bool { return t[i].Above < t[j].Above }) }

// LiteLLM 单价按一个 Token 存储，仅 Token 类字段乘一百万。
func liteTier(m *canonical.Value, suffix string, image bool) *Tier {
	value := func(field string) *float64 { return rate(m, field+suffix, 1e6) }
	i, o := value("input_cost_per_token"), value("output_cost_per_token")
	t := Tier{CacheRead: value("cache_read_input_token_cost"), CacheWrite: value("cache_creation_input_token_cost")}
	if image {
		t.ImageInput = value("input_cost_per_image_token")
		t.ImageCacheRead = value("cache_read_input_image_token_cost")
		t.ImageOutput = value("output_cost_per_image_token")
		if t.ImageOutput == nil || *t.ImageOutput == 0 {
			return nil
		}
	} else if o == nil {
		return nil
	}
	if i == nil {
		return nil
	}
	t.Input = *i
	if o != nil {
		t.Output = *o
	}
	return &t
}

var aboveTokens = regexp.MustCompile(`^input_cost_per_token_above_([0-9]+)(k|m)?_tokens$`)

func liteService(m *canonical.Value, vendor, key, suffix string, image bool) *Tier {
	base := liteTier(m, suffix, image)
	if base == nil {
		return nil
	}
	for _, name := range m.Obj.Keys() {
		field, ok := strings.CutSuffix(name, suffix)
		if !ok {
			continue
		}
		match := aboveTokens.FindStringSubmatch(field)
		if match == nil {
			continue
		}
		n, err := strconv.ParseInt(match[1], 10, 32)
		if err != nil || n <= 0 {
			return nil
		}
		switch match[2] {
		case "k":
			n *= 1000
		case "m":
			n *= 1000000
		}
		t := liteTier(m, strings.TrimPrefix(field, "input_cost_per_token")+suffix, image)
		if t == nil {
			return nil
		}
		t.Above = n
		t.Inclusive = inclusive(vendor, key, n)
		base.Tiers = append(base.Tiers, *t)
	}
	sortTiers(base.Tiers)
	return base
}

// 仅接受完整、可确定的时段。部分解析会把缺失的低峰区间错误地计为高峰。
func offPeak(m *canonical.Value) *Tier {
	t := liteTier(m, "", false)
	if t == nil {
		return nil
	}
	for _, w := range m.Lookup("windows").Items() {
		var days []int
		for _, d := range w.Lookup("weekdays").Items() {
			n, err := strconv.Atoi(d.StringValue())
			if !d.IsNumber() || err != nil || n < 1 || n > 7 {
				return nil
			}
			days = append(days, n)
		}
		h := w.Lookup("hours_utc")
		hours := h.Items()
		if h.IsString() {
			hours = []*canonical.Value{h}
		}
		if len(days) == 0 || len(hours) == 0 {
			return nil
		}
		for _, interval := range hours {
			start, end, ok := strings.Cut(interval.StringValue(), "-")
			a, err1 := time.Parse("15:04", start)
			b, err2 := time.Parse("15:04", end)
			if !ok || err1 != nil || err2 != nil {
				return nil
			}
			x, y := a.Hour()*60+a.Minute(), b.Hour()*60+b.Minute()
			if y == 0 {
				y = 1440
			}
			if x >= y {
				return nil
			}
			t.Windows = append(t.Windows, TimeWindow{Weekdays: days, StartMinute: x, EndMinute: y})
		}
	}
	if len(t.Windows) == 0 {
		return nil
	}
	return t
}

func liteEntry(vendor, key string, m *canonical.Value) (Entry, bool) {
	e := Entry{Source: "litellm", Vendor: vendor, SourceURL: LiteLLMURL}
	if src, err := url.Parse(m.Lookup("source").StringValue()); err == nil && src.Scheme == "https" && src.Host != "" && src.User == nil {
		e.SourceURL = src.String()
	}
	mode := m.Lookup("mode").StringValue()
	switch mode {
	case "video_generation":
		e.PerInputImage = rate(m, "input_cost_per_image", 1)
		e.VideoSeconds = map[string]float64{}
		for _, resolution := range []string{"480p", "720p", "1080p", "4k"} {
			if p := rate(m, "output_cost_per_second_"+resolution, 1); p != nil {
				e.VideoSeconds[resolution] = *p
			}
		}
		return e, len(e.VideoSeconds) > 0
	case "image_generation":
		// 只有 input_cost_per_image 的旧条目含义不明，不能据此认定输出价。
		if p := rate(m, "output_cost_per_image", 1); p != nil && *p > 0 && m.Lookup("output_cost_per_image_token").IsNull() && m.Lookup("input_cost_per_token").IsNull() {
			e.PerImage = p
			e.PerInputImage = rate(m, "input_cost_per_image", 1)
			return e, true
		}
	case "chat", "responses", "embedding", "":
		if specializedMedia(key) || m.Lookup("output_cost_per_image_token").IsNumber() || m.Lookup("output_cost_per_second").IsNumber() {
			return Entry{}, false
		}
	default:
		return Entry{}, false
	}
	image := mode == "image_generation"
	base := liteService(m, vendor, key, "", image)
	if base == nil {
		return Entry{}, false
	}
	e.Input, e.Output, e.CacheRead, e.CacheWrite = base.Input, base.Output, base.CacheRead, base.CacheWrite
	e.ImageInput, e.ImageCacheRead, e.ImageOutput = base.ImageInput, base.ImageCacheRead, base.ImageOutput
	e.Tiers = base.Tiers
	e.Batch = liteService(m, vendor, key, "_batches", image)
	e.Priority = liteService(m, vendor, key, "_priority", image)
	e.OffPeak = offPeak(m.Lookup("off_peak_pricing"))
	return e, true
}

// BuildLiteLLM 处理扁平目录。第三方代理前缀、转售分组和尺寸拼接键均不能成为原厂基准。
func BuildLiteLLM(parsed *canonical.Value) Index {
	out := Index{}
	if !parsed.IsObject() {
		return out
	}
	for _, id := range parsed.Obj.Keys() {
		m := parsed.Lookup(id)
		provider := m.Lookup("litellm_provider").StringValue()
		key, vendor, ok := origin(provider, id)
		if !ok {
			continue
		}
		e, ok := liteEntry(vendor, key, m)
		if _, exists := out[key]; ok && (!exists || !strings.Contains(id, "/")) {
			out[key] = e
		}
	}
	return out
}
