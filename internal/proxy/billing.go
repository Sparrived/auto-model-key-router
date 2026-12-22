package proxy

import (
	"github.com/Sparrived/auto-model-key-router/internal/canonical"
	"github.com/Sparrived/auto-model-key-router/internal/endpoint"
)

// 只向指标副本追加响应中已确认的事实，绝不回写转换流或把请求期望值当成实际产出。
func billingUsage(usage, payload *canonical.Value, path string) *canonical.Value {
	if !payload.IsObject() || failedJSON(payload) {
		return usage
	}
	tier := payload.Lookup("service_tier")
	if !tier.IsString() {
		tier = payload.Lookup("response").Lookup("service_tier")
	}
	family := endpoint.FamilyOf(path)
	if !tier.IsString() && family != endpoint.FamilyImages && family != endpoint.FamilyVideo {
		return usage
	}
	details := canonical.NewObject()
	if tier.IsString() {
		details.SetKey("service_tier", tier)
	}
	if family == endpoint.FamilyImages {
		if data := payload.Lookup("data"); data.IsArray() && data.Len() > 0 {
			valid := true
			for _, item := range data.Items() {
				if !item.Lookup("url").Truthy() && !item.Lookup("b64_json").Truthy() {
					valid = false
					break
				}
			}
			if valid {
				details.SetKey("images", canonical.NewIntValue(int64(data.Len())))
			}
		}
		if n := payload.Lookup("usage").Lookup("input_images"); n.IsNumber() {
			details.SetKey("input_images", n)
		}
	}
	// 不给查询视频状态、下载和轮询重复记账。
	if path == "videos" && (payload.Lookup("status").StringValue() == "completed" || payload.Lookup("status").StringValue() == "done") {
		for _, v := range []*canonical.Value{payload, payload.Lookup("video")} {
			if n := v.Lookup("duration"); n.IsNumber() {
				details.SetKey("video_seconds", n)
			}
			if res := v.Lookup("resolution"); res.IsString() {
				details.SetKey("resolution", res)
			}
		}
	}
	if details.Len() == 0 {
		return usage
	}
	if usage.IsObject() {
		usage = usage.Clone()
	} else {
		usage = canonical.NewObject()
	}
	usage.SetKey("billing_details", details)
	return usage
}
