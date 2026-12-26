package pricing

import (
	"math"
	"time"
)

// Details 的计量单位是 Token、张和秒；nil 与上游明确报告的零不同。
type Details struct {
	ImageInput, ImageOutput, ImageCached, Images, InputImages *int64
	VideoSeconds                                              *float64
	Resolution, ServiceTier                                   string
	RequestedServiceTier, EffectiveServiceTier                string
}

type Usage struct {
	At                                     time.Time
	Prompt, Completion, Read, Write, Total int64
	Details
}

// Charge 是唯一可加的计价结果。缺失的费用不补零；Partial 指合计只覆盖已知部分。
type Charge struct {
	Input          float64 `json:"input"`
	Output         float64 `json:"output"`
	CacheRead      float64 `json:"cache_read"`
	CacheWrite     float64 `json:"cache_write"`
	PricedRequests int64   `json:"priced_requests"`
	PricedTokens   int64   `json:"priced_tokens"`
	Requests       int64   `json:"requests"`
	Partial        bool    `json:"partial"`
}

func (c *Charge) Add(part Charge) {
	c.Input += part.Input
	c.Output += part.Output
	c.CacheRead += part.CacheRead
	c.CacheWrite += part.CacheWrite
	c.Requests += part.Requests
	c.PricedRequests += part.PricedRequests
	c.PricedTokens += part.PricedTokens
	c.Partial = c.Partial || part.Partial
}

// AllowsStandardRate 不用请求档位认定实际计价档位；特殊请求未获上游确认时也不套标准价。
func (d Details) AllowsStandardRate() bool {
	if d.ServiceTier != "" {
		return d.ServiceTier == "default" || d.ServiceTier == "standard"
	}
	tier := d.EffectiveServiceTier
	if tier == "" {
		tier = d.RequestedServiceTier
	}
	return tier == "" || tier == "auto" || tier == "standard" || tier == "default"
}

func (e Entry) rates(u Usage) (Tier, bool) {
	base := Tier{Input: e.Input, Output: e.Output, CacheRead: e.CacheRead, CacheWrite: e.CacheWrite, Tiers: e.Tiers, ImageInput: e.ImageInput, ImageOutput: e.ImageOutput, ImageCacheRead: e.ImageCacheRead}
	switch u.ServiceTier {
	case "batch":
		if e.Batch == nil {
			return Tier{}, false
		}
		base = *e.Batch
	case "priority", "fast":
		if e.Priority == nil {
			return Tier{}, false
		}
		base = *e.Priority
	default:
		if !u.AllowsStandardRate() {
			return Tier{}, false
		}
		if e.OffPeak != nil {
			if u.At.IsZero() {
				return Tier{}, false
			}
			at := u.At.UTC()
			day := (int(at.Weekday())+6)%7 + 1
			minute := at.Hour()*60 + at.Minute()
			for _, w := range e.OffPeak.Windows {
				if minute < w.StartMinute || minute >= w.EndMinute {
					continue
				}
				for _, d := range w.Weekdays {
					if d == day {
						base = *e.OffPeak
					}
				}
			}
		}
	}
	// 依据单次完整输入（含缓存）选档，整次请求使用同一费率，不按超额部分累进。
	chosen := base
	for _, t := range base.Tiers {
		if t.Above > chosen.Above && (u.Prompt > t.Above || (t.Inclusive && u.Prompt == t.Above)) {
			chosen = t
		}
	}
	return chosen, true
}

func amount(n int64, price float64) float64 { return float64(n) * price / 1e6 }

func (idx Index) Charge(model string, u Usage) Charge {
	missing := Charge{Requests: 1, Partial: true}
	e, ok := idx.Lookup(model)
	if !ok {
		return missing
	}
	r, ok := e.rates(u)
	if !ok {
		return missing
	}
	c := Charge{Requests: 1}
	if e.PerImage != nil || len(e.VideoSeconds) > 0 {
		if e.PerInputImage != nil {
			if u.InputImages == nil {
				c.Partial = true
			} else {
				c.Input = float64(*u.InputImages) * *e.PerInputImage
			}
		}
		if e.PerImage != nil {
			if u.Images == nil {
				c.Partial = true
			} else {
				c.Output = float64(*u.Images) * *e.PerImage
			}
		} else if rate, found := e.VideoSeconds[u.Resolution]; found && u.VideoSeconds != nil {
			c.Output = rate * *u.VideoSeconds
		} else {
			c.Partial = true
		}
	} else {
		if u.Prompt < 0 || u.Completion < 0 || u.Read < 0 || u.Write < 0 || u.Read > u.Prompt-u.Write || u.Prompt+u.Completion <= 0 {
			return missing
		}
		if u.Total > 0 && u.Total != u.Prompt+u.Completion {
			c.Partial = true
		}
		read, write := r.Input, r.Input
		if r.CacheRead != nil {
			read = *r.CacheRead
		}
		if r.CacheWrite != nil {
			write = *r.CacheWrite
		}
		fresh := u.Prompt - u.Read - u.Write
		if r.ImageInput != nil {
			// 缺少模态拆分时只给下限，不能把合计输入全算成图片输入。
			img, cache := int64(0), int64(0)
			if u.ImageInput != nil {
				img = *u.ImageInput
			} else if u.Prompt > 0 {
				c.Partial = true
			}
			if u.ImageCached != nil {
				cache = *u.ImageCached
			} else if img > 0 && u.Read > 0 {
				c.Partial = true
				// 不知道缓存命中了哪些图片，选择成本较低的可行分配。
				cache = max(0, img-fresh)
				if r.ImageCacheRead != nil && *r.ImageInput-*r.ImageCacheRead > r.Input-read {
					cache = min(img, u.Read)
				}
			}
			if img < 0 || cache < 0 || cache > img || cache > u.Read || img-cache > fresh {
				return missing
			}
			c.Input = amount(fresh-img+cache, r.Input) + amount(img-cache, *r.ImageInput)
			c.CacheRead = amount(u.Read-cache, read)
			if cache > 0 {
				if r.ImageCacheRead != nil {
					c.CacheRead += amount(cache, *r.ImageCacheRead)
				} else {
					c.Partial = true
				}
			}
			if u.ImageInput == nil {
				c.Input = amount(fresh, math.Min(r.Input, *r.ImageInput))
				if r.ImageCacheRead != nil {
					c.CacheRead = amount(u.Read, math.Min(read, *r.ImageCacheRead))
				}
			}
		} else {
			c.Input = amount(fresh, r.Input)
			c.CacheRead = amount(u.Read, read)
		}
		c.CacheWrite = amount(u.Write, write)
		if r.ImageOutput != nil {
			n := u.Completion
			if u.ImageOutput != nil {
				n = *u.ImageOutput
			} else if r.Output != 0 && u.Completion > 0 {
				c.Partial = true
				n = 0
			}
			if n < 0 || n > u.Completion {
				return missing
			}
			c.Output = amount(n, *r.ImageOutput) + amount(u.Completion-n, r.Output)
			if n < u.Completion && r.Output == 0 {
				c.Partial = true
			}
		} else {
			c.Output = amount(u.Completion, r.Output)
		}
	}
	total := c.Input + c.Output + c.CacheRead + c.CacheWrite
	if math.IsInf(total, 0) || math.IsNaN(total) || total < 0 {
		return missing
	}
	if !c.Partial {
		c.PricedRequests = 1
		c.PricedTokens = u.Total
		if u.Total == 0 {
			c.PricedTokens = u.Prompt + u.Completion
		}
	}
	return c
}
