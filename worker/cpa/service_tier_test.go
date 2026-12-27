package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// 仅测试子进程将模拟凭据的上游固定到回环，生产凭据导入仍不允许指定地址。
type loopbackStore struct {
	*sdkauth.FileTokenStore
	url string
}

func useLoopbackStore(url string) {
	sdkauth.RegisterTokenStore(&loopbackStore{sdkauth.NewFileTokenStore(), url})
}

func (s *loopbackStore) List(ctx context.Context) ([]*auth.Auth, error) {
	list, err := s.FileTokenStore.List(ctx)
	for _, a := range list {
		a.Attributes["base_url"] = s.url
		if a.ID == "a.json" {
			a.Attributes["priority"] = "10"
		}
	}
	return list, err
}

// 同一连接内切换策略，第二轮不能沿用首轮的内部标记或客户端伪造的标记。
func TestCodexWebsocketSpeed(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(tierHeader) != "" {
			t.Error("内部标记不能进入上游握手")
		}
		var upgrader websocket.Upgrader
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer ws.Close()
		for i, want := range []string{"priority", "", "ultrafast"} {
			var frame struct {
				Tier string `json:"service_tier"`
			}
			if err := ws.ReadJSON(&frame); err != nil {
				t.Error(err)
				return
			}
			if frame.Tier != want {
				t.Errorf("第 %d 轮发出 %q，期望 %q", i+1, frame.Tier, want)
			}
			result := fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp_%d","object":"response","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`, i)
			if err := ws.WriteMessage(websocket.TextMessage, []byte(result)); err != nil {
				t.Error(err)
				return
			}
		}
	}))
	t.Cleanup(upstream.Close)
	p, base, _ := startLoopback(t, upstream.URL, map[string]string{
		"a.json": `{"type":"codex","email":"a@example.invalid","access_token":"a","websockets":true,"amkr_service_tier_policy":"fast"}`,
	}, nil)
	client := &http.Client{Timeout: 3 * time.Second}
	defer client.CloseIdleConnections()
	manage := func(method, body string, target any) {
		t.Helper()
		r, _ := http.NewRequestWithContext(t.Context(), method, base+tierPath, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+p.ManagementKey)
		resp, err := client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 || json.NewDecoder(resp.Body).Decode(target) != nil {
			t.Fatalf("管理接口 %s: %d", method, resp.StatusCode)
		}
	}
	var list []accountTier
	manage("GET", "", &list)
	if len(list) != 1 {
		t.Fatal("账号未注册")
	}
	headers := http.Header{"Authorization": {"Bearer " + p.APIKey}, tierHeader: {"standard"}}
	ws, _, err := websocket.DefaultDialer.DialContext(t.Context(), "ws"+strings.TrimPrefix(base, "http")+"/v1/responses", headers)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	ws.SetReadDeadline(time.Now().Add(6 * time.Second))
	for i, policy := range []string{"fast", "standard", "follow"} {
		if i != 0 {
			list[0].Policy = policy
			body, _ := json.Marshal(list[0])
			manage("PATCH", string(body), &list[0])
		}
		frame := fmt.Sprintf(`{"type":"response.create","model":"gpt-6.3-astra","service_tier":"ultrafast","input":[{"type":"message","role":"user","content":"turn %d"}]}`, i)
		if err := ws.WriteMessage(websocket.TextMessage, []byte(frame)); err != nil {
			t.Fatal(err)
		}
		_, out, err := ws.ReadMessage()
		if err != nil || !strings.Contains(string(out), fmt.Sprintf(`"resp_%d"`, i)) {
			t.Fatalf("第 %d 轮未完成: %s %v", i+1, out, err)
		}
	}
}

// 同一账号、模型和客户端请求头并不唯一，交错完成的两次请求必须各自拿到本次实发档位。
func TestConcurrentCodexTierReports(t *testing.T) {
	first := make(chan struct{}, 1)
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Tier string `json:"service_tier"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		if body.Tier == "priority" {
			first <- struct{}{}
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"type":"response.completed","response":{"id":"resp_test","status":"completed","output":[],"service_tier":"default","usage":{"input_tokens":1,"output_tokens":1}}}`+"\n\n")
	}))
	t.Cleanup(upstream.Close)
	p, base, _ := startLoopback(t, upstream.URL, map[string]string{
		"a.json": `{"type":"codex","email":"a@example.invalid","access_token":"a"}`,
	}, nil)
	client := &http.Client{Timeout: 5 * time.Second}
	defer client.CloseIdleConnections()
	call := func(tier string) string {
		body := fmt.Sprintf(`{"model":"gpt-6.3-astra","input":"hi","service_tier":%q}`, tier)
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, base+"/v1/responses", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+p.APIKey)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Request-ID", "same")
		req.Header.Set(tierReportHeader, "1")
		res, err := client.Do(req)
		if err != nil {
			return err.Error()
		}
		defer res.Body.Close()
		if _, err := io.Copy(io.Discard, res.Body); err != nil {
			return err.Error()
		}
		return res.Trailer.Get(tierReportHeader)
	}
	result := make(chan string, 1)
	go func() { result <- call("fast") }()
	select {
	case <-first:
	case got := <-result:
		t.Fatalf("第一个请求未抵达模拟上游：%q", got)
	}
	second := call("ultrafast")
	close(release)
	if got := <-result; got != "follow;fast;priority;default" || second != "follow;ultrafast;ultrafast;default" {
		t.Fatalf("并发请求档位不符：%q、%q", got, second)
	}
}

func TestCodexAccountSpeed(t *testing.T) {
	type outbound struct{ account, tier, marker string }
	requests := make(chan outbound, 16)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		account := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if r.Header.Get(tierReportHeader) != "" {
			t.Error("宿主的档位报告请求头不应转发到上游")
		}
		tier, _ := body["service_tier"].(string)
		requests <- outbound{account, tier, r.Header.Get(tierHeader)}
		if account == "a" && body["instructions"] == "retry" {
			w.WriteHeader(429)
			fmt.Fprint(w, `{"error":{"message":"rate limited","type":"usage_limit_reached"}}`)
			return
		}
		if r.URL.Path == "/responses/compact" {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"id":"cmp_demo","object":"response.compaction","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"type":"response.completed","response":{"id":"resp_demo","model":"gpt-6.3-astra","object":"response","status":"completed","output":[],"service_tier":"default","usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`+"\n\n")
	}))
	t.Cleanup(upstream.Close)
	p, base, dir := startLoopback(t, upstream.URL, map[string]string{
		"a.json": `{"type":"codex","email":"a@example.invalid","access_token":"a","priority":10}`,
		"b.json": `{"type":"codex","email":"b@example.invalid","access_token":"b","amkr_service_tier_policy":"standard"}`,
	}, func(events []usageEvent) {
		for _, e := range events {
			if !e.Failed && e.ServiceTier == "ultrafast" && e.EffectiveServiceTier == "priority" && e.ResponseServiceTier == "default" {
				return
			}
		}
		t.Errorf("%d 条 SDK 用量事件中未找到客户端 ultrafast、实发 priority、上游 default 的记录", len(events))
	})
	client := &http.Client{Timeout: 5 * time.Second}
	defer client.CloseIdleConnections()
	var report string
	call := func(method, path, key, body string, status int) []byte {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, base+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set(tierHeader, "ultrafast")
		if method == "POST" {
			req.Header.Set(tierReportHeader, "1")
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		data, err := io.ReadAll(res.Body)
		if err != nil || res.StatusCode != status {
			t.Fatalf("%s %s: %d %s %v", method, path, res.StatusCode, data, err)
		}
		report = res.Trailer.Get(tierReportHeader)
		return data
	}
	var page struct {
		Files []struct {
			Name  string `json:"name"`
			Index string `json:"auth_index"`
			Kind  string `json:"account_type"`
		} `json:"files"`
	}
	if err := json.Unmarshal(call("GET", "/v8/management/credentials", p.ManagementKey, "", 200), &page); err != nil {
		t.Fatal(err)
	}
	var index string
	for _, f := range page.Files {
		if f.Name == "a.json" && f.Kind == "oauth" {
			index = f.Index
		}
	}
	if index == "" {
		t.Fatalf("管理清单未识别模拟订阅: %+v", page.Files)
	}
	var accounts []accountTier
	if err := json.Unmarshal(call("GET", tierPath, p.ManagementKey, "", 200), &accounts); err != nil || len(accounts) != 2 {
		t.Fatalf("未能查询策略: %+v %v", accounts, err)
	}
	patch := func(name, policy string, status int) {
		t.Helper()
		body := fmt.Sprintf(`{"name":%q,"auth_index":%q,"service_tier_policy":%q,"label":"demo","note":"note"}`, name, index, policy)
		call("PATCH", tierPath, p.ManagementKey, body, status)
	}
	patch("b.json", "fast", 404)
	patch("a.json", "priority", 422)
	for _, tc := range []struct{ policy, path, extra, want, report string }{
		{"", "/v1/responses", `"service_tier":"priority"`, "priority", "follow;priority;priority;default"},
		{"standard", "/v1/messages", `"speed":"fast","max_tokens":32,"messages":[{"role":"user","content":"hi"}]`, "", "standard;auto;;default"},
		{"ultrafast", "/v1/messages", `"speed":"fast","max_tokens":32,"messages":[{"role":"user","content":"hi"}]`, "ultrafast", "ultrafast;auto;ultrafast;default"},
		{"", "/v1/responses/compact", `"service_tier":"priority"`, "ultrafast", "ultrafast;priority;ultrafast;"},
		{"follow", "/v1/responses", `"service_tier":"fast"`, "priority", "follow;fast;priority;default"},
		{"fast", "/v1/responses", `"stream":true,"service_tier":"ultrafast"`, "priority", "fast;ultrafast;priority;default"},
		{"", "/v1/chat/completions", `"stream":true,"messages":[{"role":"user","content":"hi"}]`, "priority", "fast;auto;priority;default"},
		{"", "/v1/responses", `"instructions":"retry","service_tier":"ultrafast"`, "priority", "standard;ultrafast;;default"},
	} {
		if tc.policy != "" {
			patch("a.json", tc.policy, 200)
		}
		call("POST", tc.path, p.APIKey, `{"model":"gpt-6.3-astra","input":"hi",`+tc.extra+`}`, 200)
		if report != tc.report {
			t.Errorf("%s %s: 报告 %q，期望 %q", tc.policy, tc.path, report, tc.report)
		}
		select {
		case got := <-requests:
			if got != (outbound{"a", tc.want, ""}) {
				t.Fatalf("%s %s: 实发 %+v，期望 %q", tc.policy, tc.path, got, tc.want)
			}
		default:
			t.Fatal("请求未到达模拟上游")
		}
		if strings.Contains(tc.extra, "retry") {
			select {
			case got := <-requests:
				if got != (outbound{"b", "", ""}) {
					t.Fatalf("切号未重新判断: %+v", got)
				}
			default:
				t.Fatal("没有切换到备用账号")
			}
		}
	}
	var saved map[string]any
	data, err := os.ReadFile(filepath.Join(dir, "auth", "a.json"))
	if err != nil || json.Unmarshal(data, &saved) != nil || saved[tierKey] != "fast" || saved["label"] != "demo" || saved["note"] != "note" || saved["access_token"] != "a" {
		t.Fatal("策略、名称、备注与原凭据没有共同持久化")
	}
}
