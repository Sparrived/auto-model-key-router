package api

import (
	"context"
	"encoding/json"
	"net/http"
)

func fillXAIBilling(ctx context.Context, client cpaManagementClient, a *cpaAccount) {
	if a == nil || a.Provider != "xai" || a.Disabled || a.AuthIndex == "" || a.Unavailable {
		return
	}
	resp, err := client.callUpstream(ctx, a.AuthIndex, "GET", "https://cli-chat-proxy.grok.com/v1/billing", map[string]string{"Authorization": "Bearer $TOKEN$"}, "")
	if err != nil || resp.StatusCode != http.StatusOK {
		a.QuotaError = "xai billing request failed"
		return
	}
	var body struct {
		Config struct {
			MonthlyLimit struct {
				Val json.RawMessage `json:"val"`
			} `json:"monthlyLimit"`
			Used struct {
				Val json.RawMessage `json:"val"`
			} `json:"used"`
		} `json:"config"`
	}
	if json.Unmarshal([]byte(resp.Body), &body) != nil {
		a.QuotaError = "xai billing response invalid"
		return
	}
	// monthlyLimit 的名字不代表 used 与其同单位、同周期；只展示原值，不推算比例或冻结窗口。
	a.Summary = appendXAIVal(a.Summary, "xai_used", "xAI 已用（原始值）", body.Config.Used.Val)
	a.Summary = appendXAIVal(a.Summary, "xai_monthly_limit", "xAI 月上限（原始值）", body.Config.MonthlyLimit.Val)
}

func appendXAIVal(s []cpaQuotaMetric, key, label string, raw json.RawMessage) []cpaQuotaMetric {
	// 按字段解析，兼容 JSON 数值与引号包裹的十进制数；无效值不影响另一项。
	var value json.Number
	if json.Unmarshal(raw, &value) != nil {
		return s
	}
	n, err := value.Float64()
	if err != nil || n < 0 {
		return s
	}
	return append(s, cpaQuotaMetric{Key: key, Label: label, Value: n})
}
