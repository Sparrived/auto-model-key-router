package proxy

import (
	"bytes"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/Sparrived/auto-model-key-router/internal/canonical"
)

func TestMaskPreservesRouteAffinity(t *testing.T) {
	cfg := withProtection(workspaceConfig(), "mask")
	for i := range cfg.Models {
		m := &cfg.Models[i]
		m.Keys = append(m.Keys, testKey("other-"+m.ID, "https://second.test"))
	}
	env := newTestEnv(t, cfg, Options{})
	for _, explicit := range []string{"", `"prompt_cache_key":"client-42",`} {
		body := `{` + explicit + `"model":"shared","system":[{"text":"opaque-demo-credential","type":"text","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":"hello"}],"max_tokens":16}`
		payload, err := canonical.ParseString(body)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+cfg.LocalAPIKey)
		w := httptest.NewRecorder()
		c := env.handler.prepare(w, r, "messages", env.resources)
		if c == nil || c.CacheAffinityKey == nil || c.fallbackAffinity == nil {
			t.Fatalf("缺少主备亲和键：%d", w.Code)
		}
		for model, got := range map[string]string{"model-a": *c.CacheAffinityKey, "model-b": *c.fallbackAffinity} {
			if want := cacheAffinityKey("messages", payload, model); want == nil || got != *want {
				t.Fatalf("%s 未使用未遮蔽请求的亲和键", model)
			}
		}
		if bytes.Contains(c.OriginalRaw, []byte(cfg.LocalAPIKey)) || strings.Contains(canonical.DumpsOrdered(c.Payload), cfg.LocalAPIKey) || !bytes.Contains(c.OriginalRaw, []byte(`"cache_control":{"type":"ephemeral"}`)) {
			t.Fatal("缓存计算不得使明文回流或改写控制字段")
		}
	}
}

func TestMaskStableUpstreamPrefix(t *testing.T) {
	const head = `{"model":"vendor-model","prompt_cache_key":"keep-id","messages":[{"role":"system","content":"opaque-demo-credential"},{"role":"user","content":"hello"}`
	const next = `,{"role":"assistant","content":"ok"},{"role":"user","content":"continue"}]}`
	keyPath := filepath.Join(t.TempDir(), "redaction-placeholder.key")
	send := func(path, body, session, workspace string) string {
		t.Helper()
		env := newTestEnv(t, withProtection(simpleChatConfig(), "mask"), Options{RedactionKeyPath: path})
		env.route("/v1/chat/completions", jsonStep(200, chatOK))
		got := env.request("POST", "chat/completions", body, map[string]string{redactionSessionHeader: session, "X-AMKR-Workspace": workspace})
		if got.Code != 200 || len(env.transport.calls) != 1 {
			t.Fatalf("请求失败：%d", got.Code)
		}
		u := env.transport.calls[0].body
		if strings.Contains(u, env.cfg.LocalAPIKey) || !strings.Contains(u, "{{AMKR_") || !strings.Contains(u, `"prompt_cache_key":"keep-id"`) {
			t.Fatal("上游明文或缓存字段异常")
		}
		return u
	}
	first := send(keyPath, head+`]}`, "", "dev")
	key, err := os.ReadFile(keyPath)
	if err != nil || len(key) != 32 {
		t.Fatalf("独立密钥未持久化：%v", err)
	}
	second := send(keyPath, head+`]}`, strings.Repeat("s", 32), "dev")
	third := send(keyPath, head+next, strings.Repeat("t", 32), "dev")
	if first != second || !strings.HasPrefix(third, strings.TrimSuffix(first, `]}`)) {
		t.Fatal("换会话头、重建处理器或追加消息导致上游前缀漂移")
	}
	other := send(filepath.Join(t.TempDir(), "other.key"), head+`]}`, "", "dev")
	if other == first || send(keyPath, head+`]}`, "", "elsewhere") == first {
		t.Fatal("不同安装或空间不应共用同一凭据标识")
	}
	if err := os.WriteFile(keyPath, []byte("damaged"), 0600); err != nil {
		t.Fatal(err)
	}
	_ = send(keyPath, head+`]}`, "", "dev")
	if b, err := os.ReadFile(keyPath); err != nil || string(b) != "damaged" {
		t.Fatal("无效的私有密钥文件不能被覆盖")
	}
}

func TestMaskToolHistoryPreservesJSONBytes(t *testing.T) {
	// 工具参数本身是 JSON 字符串。保留模型产生的空格、数字和未命中字段的转义，
	// 否则客户端原样回放一次，也会改变模型看到的参数文本。
	cfg := withProtection(simpleChatConfig(), "mask")
	env := newTestEnv(t, cfg, Options{})
	env.route("/v1/chat/completions", jsonStep(200, chatOK))
	env.request("POST", "chat/completions", secretChat, nil)
	tag := regexp.MustCompile(`[{][{]AMKR_[a-f0-9]{32}[}][}]`).FindString(env.transport.calls[0].body)
	if tag == "" {
		t.Fatal("未遮蔽")
	}
	const layout = ` { "label": "\u0061", "weight": 1.00e+02,  "args" : [ "VALUE" ] } `
	args := strings.Replace(layout, "VALUE", tag, 1)
	tool := func(params string) string {
		return `{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"test","arguments":` + canonical.DumpsOrdered(canonical.NewString(params)) + `}}]}`
	}
	env.route("/v1/chat/completions", jsonStep(200, `{"choices":[{"message":`+tool(args)+`,"finish_reason":"tool_calls"}]}`))
	got := env.request("POST", "chat/completions", secretChat, nil)
	if got.Code != 200 {
		t.Fatal(got.Code)
	}
	response, err := canonical.Parse(got.Body.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	msg := response.Lookup("choices").Index(0).Lookup("message")
	if actual := msg.Lookup("tool_calls").Index(0).Lookup("function").Lookup("arguments").StringValue(); actual != strings.Replace(layout, "VALUE", cfg.LocalAPIKey, 1) {
		t.Error("还原时重写了不相关的 JSON 字节")
	}
	env.route("/v1/chat/completions", jsonStep(200, chatOK))
	if back := env.request("POST", "chat/completions", strings.TrimSuffix(secretChat, `]}`)+","+canonical.DumpsOrdered(msg)+`]}`, nil); back.Code != 200 {
		t.Fatal(back.Code)
	}
	up, err := canonical.ParseString(env.transport.calls[2].body)
	if err != nil {
		t.Fatal(err)
	}
	if replay := up.Lookup("messages").Index(1).Lookup("tool_calls").Index(0).Lookup("function").Lookup("arguments").StringValue(); replay != args {
		t.Fatal("重送工具调用未恢复上游原始参数字节")
	}
}

func TestRestoredHistoryIsMaskedAgain(t *testing.T) {
	// 原凭据依赖上下文才可识别，客户端重放的助手回复和工具输入中只剩裸值。
	env := newTestEnv(t, withProtection(simpleChatConfig(), "mask"), Options{})
	env.route("/v1/chat/completions", jsonStep(200, chatOK))
	const start = `{"model":"vendor-model","messages":[{"role":"user","content":"password=` + "fixture-only-781" + `"}`
	const rest = `,{"role":"assistant","content":"result fixture-only-781","tool_calls":[{"id":"c1","type":"function","function":{"name":"test","arguments":"{\"value\":\"fixture-only-781\"}"}}]},{"role":"tool","tool_call_id":"c1","content":"echo fixture-only-781"}]}`
	for _, body := range []string{start + `]}`, start + rest} {
		if got := env.request("POST", "chat/completions", body, nil); got.Code != 200 {
			t.Fatal(got.Code)
		}
	}
	a, b := env.transport.calls[0].body, env.transport.calls[1].body
	tag := regexp.MustCompile(`[{][{]AMKR_[a-f0-9]{32}[}][}]`).FindString(a)
	if tag == "" || strings.Contains(b, "fixture-only-781") || strings.Count(b, tag) != 4 || !strings.HasPrefix(b, strings.TrimSuffix(a, `]}`)) {
		t.Fatal("回放历史时发生明文泄漏或前缀漂移")
	}
}
