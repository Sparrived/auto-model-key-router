package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

type usageLines chan string

func (lines usageLines) Write(p []byte) (int, error) { lines <- string(p); return len(p), nil }

// 验证真实 SDK 全局派发器而非直接调用回调，避免注册到错误的 Manager。
func TestSDKUsageCallback(t *testing.T) {
	lines := make(usageLines, 4)
	s := startUsage(&cliproxy.Service{}, lines, "test-proof")
	defer s.close()
	read := func() usageFrame {
		t.Helper()
		select {
		case line := <-lines:
			data, ok := strings.CutPrefix(line, "AMKR_USAGE test-proof ")
			var f usageFrame
			if !ok || strings.Count(line, "\n") != 1 || strings.Contains(line, "sensitive") || json.Unmarshal([]byte(data), &f) != nil {
				t.Fatal("用量帧格式或脱敏错误")
			}
			return f
		case <-time.After(3 * time.Second):
			t.Fatal("SDK 未输出用量帧")
		}
		return usageFrame{}
	}
	first := read()
	at := time.Now().UTC().Add(-2 * time.Second)
	usage.PublishRecord(t.Context(), usage.Record{Provider: "codex", AuthIndex: "index", RequestID: "exec", Model: "model", RequestedAt: at, Latency: time.Second,
		APIKey: "sensitive-key", AuthID: "sensitive-id", Source: "sensitive-source", ResponseHeaders: http.Header{"Authorization": {"sensitive-token"}},
		ServiceTier: "sensitive-service", EffectiveServiceTier: "sensitive-tier", ResponseServiceTier: "priority",
		Detail: usage.Detail{InputTokens: 42, CacheReadTokens: 12, OutputTokens: 8, ReasoningTokens: 2, TotalTokens: 50,
			ImageInputTokens: usage.Int64Ptr(15), CachedImageTokens: usage.Int64Ptr(8), ImageOutputTokens: usage.Int64Ptr(3),
			ImageDetails: &usage.ImageDetails{Resolution: "720p", AspectRatio: "sensitive-aspect"},
			ImageCount:   usage.Int64Ptr(2), RequestedImageDetails: &usage.ImageDetails{Size: "sensitive-size"}}})
	f := read()
	if f.Event == nil || f.Event.ImageCount == nil || *f.Event.ImageCount != 2 {
		t.Fatal("实际输出张数未通过 SDK 回调传入")
	}
	d := f.Event.Tokens
	if d == nil || d.Input == nil || *d.Input != 15 || d.Cached == nil || *d.Cached != 8 || d.Output == nil || *d.Output != 3 || f.Event.ImageDetails == nil || f.Event.ImageDetails.Resolution != "720p" || f.Event.ResponseServiceTier != "priority" {
		t.Fatal("响应实际计量未正确传入")
	}
	if first.Session == "" || first.Event != nil || f.Session != first.Session || f.Seq != first.Seq+1 || f.Event == nil || f.Event.Execution != "exec" || f.Event.AuthIndex != "index" || !f.Event.Timestamp.Equal(at.Add(time.Second)) || f.Event.Breakdown.Input.CacheReadTokens != 12 || f.Event.Breakdown.TotalTokens != 50 {
		t.Fatal("执行归属、时序或缓存分类错误")
	}
}

func TestBillingDoesNotGuess(t *testing.T) {
	r := usage.Record{ServiceTier: "priority", EffectiveServiceTier: "ultrafast", Detail: usage.Detail{OutputTokens: 60, RequestedImageDetails: &usage.ImageDetails{Resolution: "1080p"}, MediaCounts: &usage.MediaCounts{AudioSeconds: usage.Float64Ptr(8), PromptMedia: usage.Int64Ptr(2)}}}
	var e usageEvent
	e.attachDetails(r)
	if e.Tokens != nil || e.ServiceTier != "priority" || e.EffectiveServiceTier != "ultrafast" || e.ResponseServiceTier != "" || e.ImageDetails != nil {
		t.Fatal("不能将请求期望、媒体总数或文本补全用量当作已知图片或视频输出")
	}
}

func TestUsageImageOutputEvidence(t *testing.T) {
	s := usageStream{queue: make(chan usageFrame, 1)}
	r := usage.Record{RequestID: "exec", AuthIndex: "acct", Model: "gpt-image-2", Detail: usage.Detail{
		RequestedImageDetails: &usage.ImageDetails{Size: "1024x1024"}, MediaCounts: &usage.MediaCounts{CompletionMedia: usage.Int64Ptr(1)},
	}}
	check := func() {
		t.Helper()
		s.HandleUsage(t.Context(), r)
		if (<-s.queue).Event.ImageCount != nil {
			t.Fatal("错误地将未知输出记为实际张数")
		}
	}
	check()
	r.Detail.ImageCount = usage.Int64Ptr(3)
	r.Failed = true
	check()
	r.Failed = false
	r.Detail.ToolUsageDetails = &usage.ToolUsageDetails{ImageGenerationCalls: usage.Int64Ptr(3)}
	check()
}

func TestUsageBackpressureMarksGap(t *testing.T) {
	s := usageStream{queue: make(chan usageFrame, 1)}
	r := usage.Record{RequestID: "exec", AuthIndex: "acct"}
	s.HandleUsage(t.Context(), r)
	s.HandleUsage(t.Context(), r)
	<-s.queue
	s.HandleUsage(t.Context(), r)
	if (<-s.queue).Dropped != 1 {
		t.Fatal("缓冲区溢出必须通知宿主")
	}
}
