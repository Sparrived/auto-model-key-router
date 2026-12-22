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
		Detail: usage.Detail{InputTokens: 42, CacheReadTokens: 12, OutputTokens: 8, ReasoningTokens: 2, TotalTokens: 50}})
	f := read()
	if first.Session == "" || first.Event != nil || f.Session != first.Session || f.Seq != first.Seq+1 || f.Event == nil || f.Event.Execution != "exec" || f.Event.AuthIndex != "index" || !f.Event.Timestamp.Equal(at.Add(time.Second)) || f.Event.Breakdown.Input.CacheReadTokens != 12 || f.Event.Breakdown.TotalTokens != 50 {
		t.Fatal("执行归属、时序或缓存分类错误")
	}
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
