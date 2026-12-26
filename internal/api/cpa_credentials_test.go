package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

var workerCredentialHTTP = &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DisableCompression: true, DisableKeepAlives: true}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func TestCredentialValidationAndRedaction(t *testing.T) {
	const state = "1234567890abcdef"
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v8/management/oauth/auth-url":
			fmt.Fprintf(w, `{"status":"ok","url":"https://example.invalid/oauth?state=%s","state":"%s"}`, state, state)
		case "/v8/management/credentials":
			if r.Method != "GET" {
				t.Error("身份变化时不得执行删除")
			}
			fmt.Fprint(w, `{"files":[{"name":"a.json","auth_index":"new"}]}`)
		case "/v8/management/oauth/status":
			http.Error(w, "secret", 500)
		default:
			t.Error("非法回调不应触发上游请求")
		}
	}))
	defer up.Close()
	c := cpaManagementClient{baseURL: up.URL, http: workerCredentialHTTP, key: "fixture"}
	for action, p := range map[string]credentialAction{
		"login": {Provider: "claude"}, "status": {State: state}, "delete": {Name: "a.json", AuthIndex: "old"},
		"callback": {Provider: "codex", State: state, URL: "http://localhost:1455/auth/callback?state=wrong&code=secret"},
	} {
		if _, err := runCredentialAction(t.Context(), c, action, p); err == nil || strings.Contains(err.Error(), "secret") {
			t.Fatal(action, "未正确拒绝或敏感信息外泄")
		}
	}
}

// 用停用的模拟凭据跨重启验证，确保能力探测和写入使用同一个托管实例。
func TestRealWorkerTierPolicy(t *testing.T) {
	bin := os.Getenv("AMKR_TEST_CPA_WORKER")
	if bin == "" {
		t.Skip("未指定独立构建的 Worker")
	}
	s, _ := workerFixture(t, bin)
	s.StartCPAWorkers(t.Context())
	const prefix = "/api/cpa-instances/demo/"
	const body = `{"name":"local.json","credential":{"type":"codex","email":"test@example.invalid","access_token":"fixture","disabled":true}}`
	if w := localWorkerCall(s, "POST", prefix+"credentials/import", body); w.Code != 200 {
		t.Fatalf("导入模拟账号: %d", w.Code)
	}
	reload := func() cpaAccount {
		t.Helper()
		if workerRequest(s, prefix+"worker/restart").Code != 200 {
			t.Fatal("重启失败")
		}
		list := listCPAAccounts(t, s).Instances[0].Accounts
		if len(list) != 1 || list[0].Name != "local.json" || !list[0].Disabled {
			t.Fatal("账号未加载或启停状态被改变")
		}
		return list[0]
	}
	a := reload()
	if a.ServiceTierPolicy != "follow" {
		t.Fatalf("默认策略不符: %q", a.ServiceTierPolicy)
	}
	patch := fmt.Sprintf(`{"name":"local.json","auth_index":%q,"service_tier_policy":"ultrafast","note":"test"}`, a.AuthIndex)
	if w := localWorkerCall(s, "PATCH", prefix+"accounts/fields", patch); w.Code != 200 {
		t.Fatalf("更新策略: %d %s", w.Code, w.Body.String())
	}
	if got := reload(); got.ServiceTierPolicy != "ultrafast" || got.Note != "test" || got.AuthIndex != a.AuthIndex {
		t.Fatal("重启后应保留同一凭据的速度与备注")
	}
}

// 仅生成本地授权地址，不打开浏览器、不换取令牌。占用固定回环端口，不能并行执行。
func TestRealWorkerCredentials(t *testing.T) {
	bin := os.Getenv("AMKR_TEST_CPA_WORKER")
	if bin == "" {
		t.Skip("未指定独立构建的 Worker")
	}
	s, _ := workerFixture(t, bin)
	s.StartCPAWorkers(t.Context())
	const prefix = "/api/cpa-instances/demo/credentials/"
	call := func(action, body string, want int) *httptest.ResponseRecorder {
		t.Helper()
		w := localWorkerCall(s, "POST", prefix+action, body)
		if w.Code != want {
			t.Fatalf("%s: %d", action, w.Code)
		}
		return w
	}
	for _, provider := range []string{"claude", "codex"} {
		w := call("login", fmt.Sprintf(`{"provider":%q}`, provider), 200)
		var result struct {
			State string `json:"state"`
		}
		if json.Unmarshal(w.Body.Bytes(), &result) != nil || result.State == "" {
			t.Fatal("缺少授权状态")
		}
		if !strings.Contains(call("status", fmt.Sprintf(`{"state":%q}`, result.State), 200).Body.String(), "wait") {
			t.Fatal("授权会话未进入等待状态")
		}
		_, callback := oauthAddresses(provider)
		r, _ := http.NewRequest("GET", callback+"?state=invalid&code=synthetic", nil)
		r.Host = r.URL.Host
		r.URL.Host = "127.0.0.1:" + r.URL.Port()
		resp, err := workerCredentialHTTP.Do(r)
		if err != nil {
			t.Fatal("回环回调未就绪", err)
		}
		resp.Body.Close()
		if resp.StatusCode != 400 {
			t.Fatal("接受了错误授权状态")
		}
	}
	const body = `{"name":"local.json","credential":{"type":"claude","email":"test@example.invalid","access_token":"fixture","disabled":true}}`
	call("import", body, 200)
	call("import", body, 409)
	if workerRequest(s, "/api/cpa-instances/demo/worker/restart").Code != 200 {
		t.Fatal("重启失败")
	}
	accounts := listCPAAccounts(t, s).Instances[0].Accounts
	if len(accounts) != 1 || accounts[0].Name != "local.json" || accounts[0].AuthIndex == "" {
		t.Fatal("凭据未加载")
	}
	call("delete", fmt.Sprintf(`{"name":"local.json","auth_index":%q}`, accounts[0].AuthIndex), 200)
	call("import", body, 409)
	if workerRequest(s, "/api/cpa-instances/demo/worker/restart").Code != 200 || len(listCPAAccounts(t, s).Instances[0].Accounts) != 0 {
		t.Fatal("删除后仍有凭据")
	}
}
