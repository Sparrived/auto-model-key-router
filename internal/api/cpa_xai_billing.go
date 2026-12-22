package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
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
	a.Summary = appendXAIVal(a.Summary, "xai_used", "xAI 已用（原始值）", body.Config.Used.Val)
	a.Summary = appendXAIVal(a.Summary, "xai_monthly_limit", "xAI 月上限（原始值）", body.Config.MonthlyLimit.Val)
}

func appendXAIVal(s []cpaQuotaMetric, key, label string, raw json.RawMessage) []cpaQuotaMetric {
	if len(raw) == 0 {
		return s
	}
	n, err := strconv.ParseFloat(string(raw), 64)
	if err != nil || n < 0 {
		return s
	}
	return append(s, cpaQuotaMetric{Key: key, Label: label, Value: n})
}
