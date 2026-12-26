package proxy

import (
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"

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
	cfg.CredentialRedaction.Restore = true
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
	// 同一请求中的可见文本允许还原，工具调用参数和其他请求均不得访问原值。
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
