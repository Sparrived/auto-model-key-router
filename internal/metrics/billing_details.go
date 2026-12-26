package metrics

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"

	"github.com/Sparrived/auto-model-key-router/internal/canonical"
)

// BillingDetails 保留计价事实和 CPA 请求档位。旧账本的 service_tier 始终表示上游响应。
type BillingDetails struct {
	ImageInput           *int64   `json:"image_input_tokens,omitempty"`
	ImageOutput          *int64   `json:"image_output_tokens,omitempty"`
	ImageCached          *int64   `json:"image_cached_tokens,omitempty"`
	Images               *int64   `json:"images,omitempty"`
	InputImages          *int64   `json:"input_images,omitempty"`
	VideoSeconds         *float64 `json:"video_seconds,omitempty"`
	Resolution           string   `json:"resolution,omitempty"`
	ServiceTier          string   `json:"service_tier,omitempty"`
	RequestedServiceTier string   `json:"requested_service_tier,omitempty"`
	EffectiveServiceTier string   `json:"effective_service_tier,omitempty"`
}

var billingResolution = regexp.MustCompile(`^(?:[1-9][0-9]{1,4}p|[1-9][0-9]?(?:\.[0-9])?k|[1-9][0-9]{1,4}x[1-9][0-9]{1,4})$`)

// 上游字符串不得直接进入账本或统计 API。
func (b BillingDetails) Clean() BillingDetails {
	for _, v := range []**int64{&b.ImageInput, &b.ImageOutput, &b.ImageCached, &b.Images, &b.InputImages} {
		if *v != nil && (**v < 0 || **v > 1<<40) {
			*v = nil
		}
	}
	if b.VideoSeconds != nil && (*b.VideoSeconds <= 0 || math.IsNaN(*b.VideoSeconds) || math.IsInf(*b.VideoSeconds, 0)) {
		b.VideoSeconds = nil
	}
	b.Resolution = strings.ToLower(strings.TrimSpace(b.Resolution))
	if b.Resolution != "" && !billingResolution.MatchString(b.Resolution) {
		b.Resolution = ""
	}
	for _, tier := range []*string{&b.ServiceTier, &b.RequestedServiceTier, &b.EffectiveServiceTier} {
		*tier = strings.ToLower(strings.TrimSpace(*tier))
		switch *tier {
		case "auto", "default", "standard", "priority", "flex", "batch", "fast", "ultrafast", "scale":
		default:
			*tier = ""
		}
	}
	return b
}

func (b BillingDetails) stored() any {
	if b == (BillingDetails{}) {
		return nil
	}
	b = b.Clean()
	if b == (BillingDetails{}) {
		return nil
	}
	data, _ := json.Marshal(b)
	return string(data)
}

// Scan 允许直接扫描 LEFT JOIN 的可空 JSON；旧记录和没有媒体数据的记录没有旁挂行。
func (b *BillingDetails) Scan(src any) error {
	*b = BillingDetails{}
	var raw []byte
	switch v := src.(type) {
	case nil:
		return nil
	case string:
		raw = []byte(v)
	case []byte:
		raw = v
	default:
		return fmt.Errorf("无效的多模态计价列类型: %T", src)
	}
	if err := json.Unmarshal(raw, b); err != nil {
		return err
	}
	*b = b.Clean()
	return nil
}

func billingCount(values ...*canonical.Value) *int64 {
	for _, v := range values {
		if v.IsNull() {
			continue
		}
		if !v.IsNumber() {
			return nil
		}
		n, err := strconv.ParseInt(v.Num, 10, 64)
		if err != nil || n < 0 || n > 1<<40 {
			return nil
		}
		return &n
	}
	return nil
}

// 与 CPA 的 OpenAI 解析优先级保持一致。只读明确分类的 image_tokens；不从补全总数推导。
func billingFromUsage(u *canonical.Value) BillingDetails {
	if !u.IsObject() {
		return BillingDetails{}
	}
	input, prompt := u.Lookup("input_tokens_details"), u.Lookup("prompt_tokens_details")
	output, completion := u.Lookup("output_tokens_details"), u.Lookup("completion_tokens_details")
	extra := u.Lookup("billing_details")
	b := BillingDetails{
		ImageInput:  billingCount(input.Lookup("image_tokens"), input.Lookup("prompt_image_tokens"), prompt.Lookup("image_tokens"), prompt.Lookup("prompt_image_tokens"), extra.Lookup("image_input_tokens")),
		ImageOutput: billingCount(output.Lookup("image_tokens"), completion.Lookup("image_tokens"), extra.Lookup("image_output_tokens")),
		ImageCached: billingCount(input.Lookup("cached_image_tokens"), input.Lookup("cached_tokens_details").Lookup("image_tokens"), prompt.Lookup("cached_image_tokens"), prompt.Lookup("cached_tokens_details").Lookup("image_tokens"), extra.Lookup("image_cached_tokens")),
		Images:      billingCount(extra.Lookup("images")),
		InputImages: billingCount(extra.Lookup("input_images")),
	}
	b.Resolution, _ = extra.Lookup("resolution").AsString()
	b.ServiceTier, _ = extra.Lookup("service_tier").AsString()
	if b.ServiceTier == "" {
		b.ServiceTier, _ = u.Lookup("service_tier").AsString()
	}
	if b.ServiceTier == "" {
		b.ServiceTier, _ = u.Lookup("attribution").Lookup("tier").AsString()
	}
	if v := extra.Lookup("video_seconds"); v.IsNumber() {
		if n, ok := v.AsFloat(); ok {
			b.VideoSeconds = &n
		}
	}
	return b
}
