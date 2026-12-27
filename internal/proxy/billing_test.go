package proxy

import (
	"net/http"
	"strings"
	"testing"
)

func TestStreamTierWithoutTokenUsage(t *testing.T) {
	env := newTestEnv(t, simpleChatConfig(), Options{})
	env.route("/v1/chat/completions", sseStep(
		`data: {"service_tier":"ultrafast","choices":[{"delta":{"content":"hello"}}]}`+"\n\n",
		`data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n",
	))
	res := env.request(http.MethodPost, "chat/completions", `{"model":"vendor-model","messages":[],"stream":true,"service_tier":"priority"}`, nil)
	rows := env.metrics.take()
	if len(rows) != 1 || rows[0].Failed || rows[0].Usage.Lookup("billing_details").Lookup("service_tier").StringValue() != "ultrafast" {
		t.Fatalf("没有 Token 用量时仍应记录上游返回的档位：%+v", rows)
	}
	if rows[0].Usage.Lookup("total_tokens") != nil || strings.Contains(res.Body.String(), "billing_details") {
		t.Fatal("记录档位不应补造 Token 或改写转发内容")
	}
}

func TestBillingFactsDoNotLeakIntoResponse(t *testing.T) {
	env := newTestEnv(t, simpleChatConfig(), Options{})
	env.route("/v1/chat/completions", sseStep("data: {\"service_tier\":\"priority\",\"choices\":[{\"delta\":{\"content\":\"hello\"}}]}\n\n", "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":123}}\n\ndata: [DONE]\n\n"))
	res := env.request(http.MethodPost, "chat/completions", `{"model":"vendor-model","messages":[],"stream":true}`, nil)
	rows := env.metrics.take()
	if len(rows) != 1 || rows[0].Usage.Lookup("billing_details").Lookup("service_tier").StringValue() != "priority" || strings.Contains(res.Body.String(), "billing_details") {
		t.Fatal(rows, res.Body.String())
	}
	p := parseJSONOrNil([]byte(`{"data":[{"url":"test"},{"b64_json":"test"}],"usage":{"input_tokens":4}}`))
	usage := billingUsage(p.Lookup("usage"), p, "images/generations")
	if usage.Lookup("billing_details").Lookup("images").PyStr() != "2" || p.Lookup("usage").Lookup("billing_details") != nil {
		t.Fatal("媒体用量丢失或污染原始响应")
	}
}
