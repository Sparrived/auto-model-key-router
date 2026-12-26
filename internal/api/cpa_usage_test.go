package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sparrived/auto-model-key-router/internal/metrics"
)

func TestCPAQueueCollect(t *testing.T) {
	store, err := metrics.Open(filepath.Join(t.TempDir(), "usage.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Now().UTC().Truncate(time.Second)
	event := fmt.Sprintf(`{"timestamp":%q,"auth_index":"a","execution_id":"e1","model":"m","failed":false,"api_key":"private","tokens":{"input_tokens":999,"output_tokens":999},"token_breakdown":{"schema_version":2,"quality":"complete","total_tokens":120,"input":{"total_tokens":100,"uncached_tokens":60,"cache_read_tokens":30,"cache_write_tokens":10},"output":{"total_tokens":20,"non_reasoning_tokens":15,"reasoning_tokens":5}}}`, now.Format(time.RFC3339))
	first := "[" + strings.Repeat(event+",", 199) + event + "]"
	second := "[" + strings.Replace(event, `"e1"`, `"e2","latency_ms":120000`, 1) + "]"
	var calls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.RequestURI() != "/v8/management/observability/usage/queue?count=200" || r.Header.Get("Authorization") != "Bearer test" {
			t.Error("错误的管理面调用")
		}
		calls++
		if calls == 1 {
			fmt.Fprint(w, first)
		} else {
			fmt.Fprint(w, second)
		}
	}))
	defer server.Close()
	client := cpaManagementClient{baseURL: server.URL, key: "test", http: server.Client()}
	n, err := collectCPAUsage(t.Context(), client, store, "i")
	if err != nil || n != 2 || calls != 2 {
		t.Fatalf("满批续取、去重错误: %d %d %v", n, calls, err)
	}
	rows, err := store.CPAUsage(t.Context(), quotaSeriesID("i", "a"), now.Unix()-1, now.Unix()+120)
	if err != nil || len(rows) != 2 || rows[1].At != now.Unix()+120 || rows[0].Prompt != 100 || rows[0].Completion != 20 || rows[0].CacheRead != 30 || rows[0].CacheWrite != 10 {
		t.Fatalf("v2 重复计算缓存或推理: %+v %v", rows, err)
	}
}

func TestCPAQueueCoverageErrors(t *testing.T) {
	store, err := metrics.Open(filepath.Join(t.TempDir(), "usage.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for _, body := range []string{"[]", "null", "", `{"error":"private"}`, `[{"auth_index":"private"}]`, "404"} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if body == "404" {
				http.Error(w, "private", 404)
				return
			}
			fmt.Fprint(w, body)
		}))
		_, err := collectCPAUsage(t.Context(), cpaManagementClient{baseURL: srv.URL, key: "test", http: srv.Client()}, store, "i")
		srv.Close()
		if (err == nil) != (body == "[]") || (err != nil && strings.Contains(err.Error(), "private")) {
			t.Fatalf("格式判断或脱敏错误 %q: %v", body, err)
		}
		var upstream *cpaManagementError
		if body == "404" && (!errors.As(err, &upstream) || upstream.status != 404) {
			t.Fatal("未保留 HTTP 状态码")
		}
	}
}

func TestCPAQueueTokenSemantics(t *testing.T) {
	for _, tc := range []struct {
		provider           string
		prompt, completion int64
	}{{"claude", 140, 25}, {"gemini", 100, 25}, {"codex", 100, 20}} {
		e := cpaUsageEvent{Provider: tc.provider}
		if err := json.Unmarshal([]byte(`{"tokens":{"input_tokens":100,"output_tokens":20,"cached_tokens":30,"cache_creation_tokens":10,"reasoning_tokens":5}}`), &e); err != nil {
			t.Fatal(err)
		}
		r, ok := e.usage()
		if !ok || r.Prompt != tc.prompt || r.Completion != tc.completion {
			t.Errorf("旧版口径 %s: %+v", tc.provider, r)
		}
		e.Breakdown = &cpaUsageBreakdown{Version: 2, Quality: "unclassified"}
		if _, ok := e.usage(); ok {
			t.Fatal("不能用旧字段覆盖分类异常")
		}
	}
}

func TestCPABillingDimensions(t *testing.T) {
	var event cpaUsageEvent
	if err := json.Unmarshal([]byte(`{"auth_index":"a","execution_id":"x","timestamp":"2026-12-22T08:00:00Z","failed":false,
		"model":"gpt-image-2.6-sunburst","image_count":3,"service_tier":"flex","effective_service_tier":"ultrafast","response_service_tier":"priority",
		"tokens":{"image_input_tokens":20,"cached_image_tokens":5,"image_output_tokens":15},
		"image_details":{"size":"1024x1024"},"requested_image_details":{"size":"2048x2048"},
		"token_breakdown":{"schema_version":2,"quality":"complete","total_tokens":70,
		"input":{"total_tokens":50,"uncached_tokens":40,"cache_read_tokens":10},"output":{"total_tokens":20,"non_reasoning_tokens":20}}}`), &event); err != nil {
		t.Fatal(err)
	}
	row, ok := event.execution("i")
	b := row.Billing
	if b.RequestedServiceTier != "flex" || b.EffectiveServiceTier != "ultrafast" || b.ServiceTier != "priority" {
		t.Fatalf("三类档位不能混用: %+v", b)
	}
	if !ok || row.Incomplete || row.Prompt != 50 || row.Completion != 20 || b.ImageInput == nil || *b.ImageInput != 20 || b.ImageOutput == nil || *b.ImageOutput != 15 || b.ImageCached == nil || *b.ImageCached != 5 || b.Images == nil || *b.Images != 3 || b.ServiceTier != "priority" || b.Resolution != "1024x1024" {
		t.Fatalf("模态应是总额的子项且仅取响应值：%+v", row)
	}
	var video cpaUsageEvent
	if err := json.Unmarshal([]byte(`{"auth_index":"a","execution_id":"x","timestamp":"2026-12-22T08:00:00Z","failed":false,"model":"grok-imagine-video-1.5-lite","media_counts":{"audio_seconds":8,"prompt_media":3},"effective_service_tier":"priority","requested_image_details":{"resolution":"720p"}}`), &video); err != nil {
		t.Fatal(err)
	}
	if row, ok := video.execution("i"); !ok || row.Billing != (metrics.BillingDetails{EffectiveServiceTier: "priority"}) {
		t.Fatal("不可靠的请求档位、时长或分辨率被用于计价")
	}
}

func TestCPAImageOutputEvidence(t *testing.T) {
	for _, tc := range []struct {
		fields string
		image  bool
		count  int64
	}{
		{`"model":"gpt-image-2.6-sunburst","image_count":2`, true, 2},
		{`"model":"grok-imagine-image","image_count":3`, true, 3},
		{`"model":"gpt-image-2","generate":false,"image_count":1`, true, -1},
		{`"model":"alias","endpoint":"POST /v1/images/edits","image_count":0`, true, 0},
		{`"model":"gpt-image-2","image_count":"2"`, true, -1},
		{`"model":"gpt-image-2","image_count":-1`, true, -1},
		{`"model":"gpt-image-2","requested_image_details":{"n":4},"image_details":{"size":"1024x1024"}`, true, -1},
		{`"model":"alias","endpoint":"POST /v1/images/generations","tokens":{"image_count":3}`, true, -1},
		{`"model":"gpt-6.3-astra","image_count":0`, false, -1},
		{`"model":"gpt-6.3-astra","endpoint":"POST /v1/images/generations"`, false, -1},
		{`"model":"gpt-6.3-astra","image_count":2,"tool_usage_details":{"image_generation_calls":2}`, false, -1},
		{`"model":"grok-imagine-video-1.5-lite","media_counts":{"completion_media":1},"image_details":{"resolution":"720p"}`, false, -1},
	} {
		var event cpaUsageEvent
		if err := json.Unmarshal([]byte(`{"auth_index":"a","execution_id":"x","timestamp":"2026-12-22T08:00:00Z","failed":false,`+tc.fields+`}`), &event); err != nil {
			t.Fatal(err)
		}
		row, ok := event.execution("i")
		if !ok || !row.Incomplete || row.ImageRequest != tc.image || (row.ImageCount == nil) != (tc.count < 0) || (row.ImageCount != nil && *row.ImageCount != tc.count) {
			t.Fatalf("%s: %+v", tc.fields, row)
		}
		*event.Failed = true
		if row, ok := event.execution("i"); !ok || row.ImageCount != nil || row.ImageRequest != tc.image {
			t.Fatalf("失败执行 %s: %+v", tc.fields, row)
		}
	}
}
