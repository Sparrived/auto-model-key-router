package proxy

import (
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Sparrived/auto-model-key-router/internal/config"
)

const secretChat = `{"model":"vendor-model","messages":[{"role":"user","content":"opaque-demo-credential"}]}`
const chatOK = `{"choices":[{"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}]}`

func withProtection(cfg *config.RouterConfig, action string) *config.RouterConfig {
	cfg.LocalAPIKey = "opaque-demo-credential"
	cfg.CredentialRedaction = config.CredentialRedactionConfig{Enabled: true, Action: action}
	return cfg
}

func TestRedactionRetryRestoreAndIsolation(t *testing.T) {
	cfg := withProtection(simpleChatConfig(), "mask")
	env := newTestEnv(t, cfg, Options{})
	env.route("/v1/chat/completions", jsonStep(400, `{"error":{"message":"unsupported tool"}}`), jsonStep(200, chatOK))
	first := env.request(http.MethodPost, "chat/completions", secretChat, nil)
	if first.Code != 200 || len(env.transport.calls) != 2 {
		t.Fatalf("工具过滤重试失败：%d / %d", first.Code, len(env.transport.calls))
	}
	tag := regexp.MustCompile(`[{][{]AMKR_[a-f0-9]{32}[}][}]`).FindString(env.transport.calls[0].body)
	for _, call := range env.transport.calls {
		if tag == "" || !strings.Contains(call.body, tag) || strings.Contains(call.body, cfg.LocalAPIKey) || call.headers["authorization"] != "Bearer sk-k1" {
			t.Fatal("重试必须沿用脱敏正文且不得改动代理鉴权")
		}
	}
	// 正文需要还原；此处 arguments 并非合法 JSON 对象，不能把明文写进畸形调用。
	response := fmt.Sprintf(`{"choices":[{"message":{"role":"assistant","content":%q,"tool_calls":[{"function":{"arguments":%q}}]},"finish_reason":"stop"}]}`, tag, tag)
	env.route("/v1/chat/completions", jsonStep(200, response))
	got := env.request(http.MethodPost, "chat/completions", secretChat, nil)
	if got.Code != 200 || strings.Count(got.Body.String(), cfg.LocalAPIKey) != 1 || !strings.Contains(got.Body.String(), `"arguments":"`+tag+`"`) {
		t.Fatal("未在最终普通文本出口按字段还原")
	}
	other := env.request(http.MethodPost, "chat/completions", secretChat, map[string]string{config.WorkspaceHeader: "other"})
	if strings.Contains(other.Body.String(), cfg.LocalAPIKey) || !strings.Contains(other.Body.String(), tag) {
		t.Fatal("跨空间回显不得调用原请求映射")
	}
	clean := env.request(http.MethodPost, "chat/completions", strings.Replace(secretChat, cfg.LocalAPIKey, "hello", 1), nil)
	if clean.Body.String() != response {
		t.Fatal("未命中的新请求不应还原或重编码响应")
	}
	stream := fmt.Sprintf(`data: {"choices":[{"index":0,"delta":{"content":%q}}]}`+"\n\n"+`data: {"choices":[{"index":0,"delta":{"content":%q},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n", tag[:9], tag[9:])
	env.route("/v1/chat/completions", sseStep(stream))
	got = env.request(http.MethodPost, "chat/completions", strings.Replace(secretChat, `{"model"`, `{"stream":true,"model"`, 1), nil)
	if got.Code != 200 || !strings.Contains(got.Body.String(), cfg.LocalAPIKey) || !strings.Contains(got.Body.String(), "[DONE]") || strings.Contains(got.Body.String(), "{{AMKR_") {
		t.Fatalf("流式出口还原失败：%d", got.Code)
	}
}

func TestRedactionTerminalHandleRoundTrip(t *testing.T) {
	// 终端工具必须拿到原始句柄，不能指望响应侧替工具参数回填秘密。
	const id = "pty-1"
	const request = `{"model":"vendor-model","messages":[{"role":"assistant","tool_calls":[{"id":"call1","type":"function","function":{"name":"terminal_open","arguments":"{}"}}]},{"role":"tool","tool_call_id":"call1","content":"{\"sessionId\":\"` + id + `\",\"type\":\"shell\"}"}]}`
	const reply = `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"call2","type":"function","function":{"name":"terminal_send","arguments":"{\"sessionId\":\"` + id + `\",\"text\":\"echo ok\"}"}}]},"finish_reason":"tool_calls"}]}`
	for _, action := range []string{"mask", "block"} {
		cfg := withProtection(simpleChatConfig(), action)
		env := newTestEnv(t, cfg, Options{})
		env.route("/v1/chat/completions", jsonStep(http.StatusOK, reply))
		got := env.request(http.MethodPost, "chat/completions", request, nil)
		if got.Code != 200 || len(env.transport.calls) != 1 || !strings.Contains(env.transport.calls[0].body, id) || !strings.Contains(got.Body.String(), id) {
			t.Errorf("%s 破坏了终端会话续用，状态 %d", action, got.Code)
		}
	}
}

func TestTransparentToolArguments(t *testing.T) {
	cfg := withProtection(simpleChatConfig(), "mask")
	env := newTestEnv(t, cfg, Options{})
	env.route("/v1/chat/completions", jsonStep(200, chatOK))
	if got := env.request("POST", "chat/completions", secretChat, nil); got.Code != 200 {
		t.Fatal(got.Code)
	}
	tag := regexp.MustCompile(`[{][{]AMKR_[a-f0-9]{32}[}][}]`).FindString(env.transport.calls[0].body)
	if tag == "" {
		t.Fatal("上游未收到占位符")
	}
	args := `{"sessionId":"` + tag + `"}`
	reply := fmt.Sprintf(`{"choices":[{"message":{"role":"assistant","content":%q,"tool_calls":[{"type":"function","function":{"name":"terminal_send","arguments":%q}}]},"finish_reason":"tool_calls"}]}`, tag, args)
	env.route("/v1/chat/completions", jsonStep(200, reply))
	got := env.request("POST", "chat/completions", secretChat, nil)
	if got.Code != 200 || strings.Count(got.Body.String(), cfg.LocalAPIKey) != 2 || strings.Contains(got.Body.String(), tag) {
		t.Fatalf("普通响应还原范围错误：%s", got.Body.String())
	}
	frame := func(part string) string {
		return fmt.Sprintf(`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":%q}}]}}]}`+"\n\n", part)
	}
	env.route("/v1/chat/completions", sseStep(frame(args[:20]), frame(args[20:]), "data: [DONE]\n\n"))
	got = env.request("POST", "chat/completions", strings.Replace(secretChat, `{"model"`, `{"stream":true,"model"`, 1), nil)
	if got.Code != 200 || !strings.Contains(got.Body.String(), "[DONE]") || !strings.Contains(got.Body.String(), cfg.LocalAPIKey) {
		t.Fatalf("流式响应还原范围错误：%s", got.Body.String())
	}
	for _, sent := range env.transport.calls {
		if !strings.Contains(sent.body, tag) || strings.Contains(sent.body, cfg.LocalAPIKey) {
			t.Fatal("回填不能改变已遮蔽的上游正文")
		}
	}
}

func TestRestoreSessionRequiresCurrentReferenceAndSameIdentity(t *testing.T) {
	cfg := withProtection(simpleChatConfig(), "mask")
	cfg.AccessKeys = []config.AccessKeyConfig{{ID: "one", Key: "sample-user-a", Enabled: true}, {ID: "two", Key: "sample-user-b", Enabled: true}}
	env := newTestEnv(t, cfg, Options{})
	const session = "11e22fa6026543cebe41fb9d41ebb782"
	headers := func(key, workspace, id string) map[string]string {
		return map[string]string{"Authorization": "Bearer " + key, config.WorkspaceHeader: workspace, redactionSessionHeader: id}
	}
	first := headers("sample-user-a", "dev", session)
	env.route("/v1/chat/completions", jsonStep(200, chatOK))
	if got := env.request("POST", "chat/completions", secretChat, first); got.Code != 200 {
		t.Fatal(got.Code)
	}
	tag := regexp.MustCompile(`[{][{]AMKR_[a-f0-9]{32}[}][}]`).FindString(env.transport.calls[0].body)
	if tag == "" {
		t.Fatal("缺少初始占位符")
	}
	args := `{"sessionId":"` + tag + `"}`
	history := fmt.Sprintf(`{"model":"vendor-model","messages":[{"role":"tool","tool_call_id":"abc","content":%q}]}`, args)
	response := fmt.Sprintf(`{"choices":[{"message":{"tool_calls":[{"function":{"name":"terminal_send","arguments":%q}}]},"finish_reason":"tool_calls"}]}`, args)
	env.route("/v1/chat/completions", jsonStep(200, response))
	for _, tc := range []struct {
		name  string
		req   string
		hdr   map[string]string
		allow bool
	}{
		{"同会话回放", history, first, true},
		{"无引用", strings.Replace(secretChat, cfg.LocalAPIKey, "hello", 1), first, false},
		{"另一用户", history, headers("sample-user-b", "dev", session), false},
		{"另一空间", history, headers("sample-user-a", "prod", session), false},
		{"另一会话", history, headers("sample-user-a", "dev", session+"a"), false},
		{"缺少会话头", history, headers("sample-user-a", "dev", ""), false},
		{"不合规会话头", history, headers("sample-user-a", "dev", "public"), false},
	} {
		got := env.request("POST", "chat/completions", tc.req, tc.hdr)
		if got.Code != 200 || strings.Contains(got.Body.String(), cfg.LocalAPIKey) != tc.allow || strings.Contains(got.Body.String(), tag) == tc.allow {
			t.Errorf("%s：回填隔离失败：%d", tc.name, got.Code)
		}
	}
	for _, call := range env.transport.calls {
		if call.headers[strings.ToLower(redactionSessionHeader)] != "" || strings.Contains(call.body, cfg.LocalAPIKey) || strings.Contains(call.body, session) {
			t.Fatal("会话信息或明文不可转发")
		}
	}
	if !strings.Contains(env.transport.calls[1].body, tag) {
		t.Fatal("工具历史占位符被再次遮蔽")
	}
	// 模拟客户端重放旧上下文：过期时即使定时清理尚未执行，也不能再交付旧明文。
	sessions := &env.handler.redaction.forConfig(cfg).sessions
	sessions.mu.Lock()
	for _, entry := range sessions.entries {
		entry.expires = time.Time{}
	}
	sessions.mu.Unlock()
	if got := env.request("POST", "chat/completions", history, first); got.Code != 200 || !strings.Contains(got.Body.String(), tag) || strings.Contains(got.Body.String(), cfg.LocalAPIKey) {
		t.Fatal("已过期的会话仍可回填")
	}
}

func TestRestoreSessionBudget(t *testing.T) {
	var sessions redactionSessions
	store := func(i int) {
		sessions.save(fmt.Sprint(i), map[string]string{"tag": "fixture", "huge": strings.Repeat("x", maxSessionBytes)})
	}
	for i := 0; i < maxSessions; i++ {
		store(i)
	}
	// 固定最早条目，避免系统时钟粒度让多条记录同龄。
	sessions.mu.Lock()
	sessions.entries["0"].expires = time.Now().Add(time.Minute)
	sessions.mu.Unlock()
	store(maxSessions)
	if sessions.load("0") != nil {
		t.Fatal("会话已满时没有释放最早的映射")
	}
	if got := sessions.load(fmt.Sprint(maxSessions)); got["tag"] != "fixture" || len(got) != 1 {
		t.Fatal("新会话无法加入或保留了超限的敏感数据")
	}
}

func TestRedactionBlockAndScope(t *testing.T) {
	cfg := withProtection(simpleChatConfig(), "block")
	cfg.CredentialRedaction.Workspaces = map[string]config.RedactionWorkspace{"team": {Action: "warn"}}
	cfg.Workspaces = []config.WorkspaceConfig{{Name: "team", InferenceKey: "team-inference"}}
	cfg.AccessKeys = []config.AccessKeyConfig{{ID: "limited", Key: "user-key", Enabled: true}}
	logger, logs := capturingLogger()
	env := newTestEnv(t, cfg, Options{Logger: logger})
	for _, headers := range []map[string]string{nil, {"Authorization": "Bearer user-key", config.WorkspaceHeader: "team"}} {
		got := env.request(http.MethodPost, "chat/completions", secretChat, headers)
		if got.Code != 400 || len(env.transport.calls) != 0 || env.metrics.Count() != 0 || env.pool.IsCoolingDown("vendor-model", "k1") || strings.Contains(got.Body.String(), cfg.LocalAPIKey) {
			t.Fatal("本地拦截必须无上游调用、指标、冷却和敏感回显")
		}
	}
	env.route("/v1/chat/completions", jsonStep(200, chatOK))
	got := env.request(http.MethodPost, "chat/completions", secretChat, map[string]string{"Authorization": "Bearer team-inference", config.WorkspaceHeader: "other"})
	if got.Code != 200 || len(env.transport.calls) != 1 || !strings.Contains(env.transport.calls[0].body, cfg.LocalAPIKey) || !strings.Contains(logs.String(), "告警") && !strings.Contains(logs.String(), "警告") || strings.Contains(logs.String(), cfg.LocalAPIKey) {
		t.Fatal("推理密钥必须按绑定空间告警放行，只记录分类")
	}
}

func TestRedactionTrustedRoute(t *testing.T) {
	for _, scenario := range []string{"仅可信目标", "混合供应商", "未获模型权限", "未获空间权限", "未获供应商权限", "失败不得回退"} {
		t.Run(scenario, func(t *testing.T) {
			cfg := withProtection(workspaceConfig(), "route")
			cfg.Models[0].Keys[0].Provider = "remote"
			cfg.Models[1].Keys[0].Provider = "local"
			cfg.CredentialRedaction.TrustedModel = "model-b"
			cfg.CredentialRedaction.TrustedProviders = []string{"local"}
			name, status := "model-a", 200
			headers := map[string]string{}
			switch scenario {
			case "混合供应商":
				cfg.Models[1].Keys = append(cfg.Models[1].Keys, cfg.Models[0].Keys[0])
			case "未获模型权限", "未获供应商权限":
				key := config.AccessKeyConfig{ID: "reader", Key: "reader-key", Enabled: true}
				if scenario == "未获模型权限" {
					key.Models = []string{"model-a"}
				} else {
					key.Providers = []string{"remote"}
				}
				cfg.AccessKeys = []config.AccessKeyConfig{key}
				headers["Authorization"] = "Bearer reader-key"
			case "未获空间权限":
				cfg.Workspaces = []config.WorkspaceConfig{{Name: "team", InferenceKey: "team-key", Models: []string{"model-a"}}}
				headers["Authorization"] = "Bearer team-key"
			case "失败不得回退":
				name, status = "shared", 500
				cfg.Tasks[0].FallbackModel = "model-a"
			}
			env := newTestEnv(t, cfg, Options{})
			env.route("/v1/chat/completions", jsonStep(status, chatOK))
			got := env.request(http.MethodPost, "chat/completions", strings.Replace(secretChat, "vendor-model", name, 1), headers)
			if scenario != "仅可信目标" && scenario != "失败不得回退" {
				if got.Code != 503 || len(env.transport.calls) != 0 {
					t.Fatalf("不可用路由未在本地拒绝：%d", got.Code)
				}
				return
			}
			if got.Code != status || len(env.transport.calls) == 0 {
				t.Fatalf("目标没有收到预期请求：%d", got.Code)
			}
			for _, call := range env.transport.calls {
				if call.headers["authorization"] != "Bearer sk-kb" || !strings.Contains(call.body, cfg.LocalAPIKey) || !strings.Contains(call.body, `"model":"model-b"`) {
					t.Fatal("明文只能发送至指定可信目标")
				}
			}
		})
	}
}

func TestRedactionSurvivesNativeDowngradeAndModelFallback(t *testing.T) {
	cfg := withProtection(workspaceConfig(), "mask")
	cfg.Models[0].NativeFirst = true
	env := newTestEnv(t, cfg, Options{})
	if err := env.pool.UpdateNativeEndpoint("https://a.test", true, "v1/messages", "supported"); err != nil {
		t.Fatal(err)
	}
	env.route("/v1/messages", jsonStep(404, `{"error":"not found"}`))
	env.route("/v1/chat/completions", jsonStep(500, `{"error":"temporary"}`), jsonStep(500, `{"error":"temporary"}`), jsonStep(200, chatOK))
	body := strings.Replace(secretChat, `"model":"vendor-model"`, `"model":"shared","max_tokens":16`, 1)
	got := env.request(http.MethodPost, "messages", body, nil)
	calls := env.transport.calls
	if got.Code != 200 || got.Header().Get("X-AMKR-Fallback") != "true" || len(calls) < 3 || calls[0].path != "/v1/messages" || calls[1].path != "/v1/chat/completions" || !strings.Contains(calls[len(calls)-1].body, `"model":"model-b"`) {
		t.Fatalf("没有实际走完原生降级和任务备选路径：%d %v", got.Code, describeUpstreams(calls))
	}
	tag := regexp.MustCompile(`[{][{]AMKR_[a-f0-9]{32}[}][}]`).FindString(calls[0].body)
	for _, call := range calls {
		if tag == "" || strings.Contains(call.body, cfg.LocalAPIKey) || !strings.Contains(call.body, tag) {
			t.Fatal("降级或改用备选模型时丢失脱敏结果")
		}
	}
}

// 在途请求已经持有旧代资源；下一次新请求必须直接使用新规则和新的受管值。
func TestRedactionRuntimeReplacement(t *testing.T) {
	old := withProtection(simpleChatConfig(), "mask")
	old.CredentialRedaction.Rules = []config.RedactionRule{{Name: "dev", Pattern: "sample-alpha"}}
	env := newTestEnv(t, old, Options{})
	env.route("/v1/chat/completions", jsonStep(200, chatOK))
	const body = `{"model":"vendor-model","messages":[{"role":"user","content":"sample-alpha sample-beta next-managed"}]}`
	if got := env.request("POST", "chat/completions", body, nil); got.Code != 200 || len(env.transport.calls) != 1 {
		t.Fatal("旧代路由失败")
	}
	if b := env.transport.calls[0].body; strings.Contains(b, "sample-alpha") || !strings.Contains(b, "sample-beta next-managed") {
		t.Fatal("旧代应只匹配第一条规则")
	}
	next := withProtection(simpleChatConfig(), "mask")
	next.CredentialRedaction.Rules = []config.RedactionRule{{Name: "dev", Pattern: "sample-beta"}}
	next.Models[0].Keys[0].APIKey = "next-managed"
	replacement := newTestEnv(t, next, Options{})
	replacement.route("/v1/chat/completions", jsonStep(200, chatOK))
	if err := env.manager.Replace(replacement.resources); err != nil {
		t.Fatal(err)
	}
	if got := env.request("POST", "chat/completions", body, nil); got.Code != 200 || len(replacement.transport.calls) != 1 {
		t.Fatal("换代后未使用新的运行资源")
	}
	if b := replacement.transport.calls[0].body; !strings.Contains(b, "sample-alpha") || strings.Contains(b, "sample-beta") || strings.Contains(b, "next-managed") {
		t.Fatal("换代后仍有旧规则生效或未保护新凭据")
	}
}

func TestRedactionErrorBeforeTruncation(t *testing.T) {
	cfg := simpleChatConfig()
	cfg.Models[0].Keys[0].APIKey = "opaque-managed-upstream"
	logger, logs := capturingLogger()
	env := newTestEnv(t, cfg, Options{Logger: logger})
	msg := strings.Repeat("x", 290) + cfg.Models[0].Keys[0].APIKey
	env.route("/v1/chat/completions", jsonStep(402, fmt.Sprintf(`{"error":{"message":%q}}`, msg)))
	got := env.request(http.MethodPost, "chat/completions", secretChat, nil)
	if got.Code != 402 || !strings.Contains(logs.String(), "已省略") || strings.Contains(logs.String(), "opaque-") {
		t.Fatal("非 200 日志不应泄露截断的密钥前缀")
	}
	if state, ok := env.pool.BalanceState("vendor-model", "k1"); !ok || strings.Contains(state.Reason, "opaque-") {
		t.Fatal("余额限流原因不能另存上游敏感摘要")
	}
}

func TestRedactionUpstreamLogBoundaries(t *testing.T) {
	for _, msg := range []string{
		`curl -H "Cookie: pref=redtest998; user=otherdemo999" https://example.invalid`,
		`{"Cookie":"pref=redtest998; user=otherdemo999"}`,
		`{"password":"fake\"SUFFIX-88329"}`,
		`密码：测例123`, `{"password":"d3m0"}`,
	} {
		logger, logs := capturingLogger()
		env := newTestEnv(t, simpleChatConfig(), Options{Logger: logger})
		env.route("/v1/chat/completions", jsonStep(402, fmt.Sprintf(`{"error":{"message":%q}}`, msg)))
		got := env.request(http.MethodPost, "chat/completions", secretChat, nil)
		state, ok := env.pool.BalanceState("vendor-model", "k1")
		if got.Code != 402 || !ok || !strings.Contains(state.Reason, "已省略") || !strings.Contains(logs.String(), "已省略") {
			t.Errorf("日志或余额摘要未清洗：%s", msg)
		}
	}
}
