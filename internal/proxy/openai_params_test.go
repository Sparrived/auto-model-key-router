package proxy

import (
	"net/http"
	"strings"
	"testing"

	"github.com/Sparrived/auto-model-key-router/internal/config"
)

// 同一别名、同一上游模型，换到兼容服务时必须从下游原始载荷重新构造。
func TestOfficialOpenAIParamsFollowSelectedKey(t *testing.T) {
	cfg := simpleChatConfig()
	m := &cfg.Models[0]
	m.Aliases = []string{"open-viking"}
	m.RoutingMode = "priority"
	m.Keys = []config.KeyConfig{testKey("k1", "https://api.openai.com"), testKey("k2", "https://api.openai.com.example.test")}
	for i := range m.Keys {
		m.Keys[i].UpstreamModel = "gpt-6-luna"
	}
	env := newTestEnv(t, cfg, Options{})
	env.route("/v1/chat/completions", jsonStep(500, `{"error":{"message":"retry"}}`),
		jsonStep(200, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
	resp := env.request(http.MethodPost, "chat/completions", `{"model":"open-viking","messages":[],
		"max_tokens":4096,"temperature":0,"top_p":0.8,"logprobs":true,"top_logprobs":2,"stop":"END"}`, nil)
	if resp.Code != 200 || len(env.transport.calls) != 2 {
		t.Fatalf("status=%d calls=%v", resp.Code, describeUpstreams(env.transport.calls))
	}
	official := mustParseCanonical(t, env.transport.calls[0].body)
	other := mustParseCanonical(t, env.transport.calls[1].body)
	if n, _ := official.Lookup("max_completion_tokens").AsInt(); n != 4096 || official.Lookup("model").StringValue() != "gpt-6-luna" || official.Lookup("reasoning_effort") != nil {
		t.Fatalf("官方端点没有按真实模型与默认推理转换: %s", env.transport.calls[0].body)
	}
	for _, key := range []string{"max_tokens", "temperature", "top_p", "logprobs", "top_logprobs", "stop"} {
		if official.Lookup(key) != nil || other.Lookup(key) == nil || other.Lookup("max_completion_tokens") != nil {
			t.Fatalf("字段 %s 未按上游隔离: %s / %s", key, env.transport.calls[0].body, env.transport.calls[1].body)
		}
	}
}

func TestOfficialOpenAIChatToolRetry(t *testing.T) {
	cfg := simpleChatConfig()
	cfg.Models[0].Keys[0].BaseURL = "https://api.openai.com:443"
	cfg.Models[0].Keys[0].UpstreamModel = "gpt-6-luna"
	env := newTestEnv(t, cfg, Options{})
	env.route("/v1/chat/completions", jsonStep(400, `{"error":{"message":"invalid tools schema","param":"tools"}}`),
		jsonStep(200, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
	resp := env.request(http.MethodPost, "chat/completions", `{"model":"vendor-model","messages":[],
		"max_tokens":16,"max_completion_tokens":512,"reasoning_effort":"none","temperature":0,
		"tools":[{"type":"function","function":{"name":"keep"}},{"type":"other"}]}`, nil)
	if resp.Code != 200 || len(env.transport.calls) != 2 {
		t.Fatalf("status=%d calls=%v", resp.Code, describeUpstreams(env.transport.calls))
	}
	for _, call := range env.transport.calls {
		body := mustParseCanonical(t, call.body)
		limit, _ := body.Lookup("max_completion_tokens").AsInt()
		if limit != 512 || body.Lookup("max_tokens") != nil || body.Lookup("temperature") == nil ||
			body.Lookup("reasoning_effort").StringValue() != "none" || body.Lookup("tools").Index(0).Lookup("function").Lookup("name").StringValue() != "keep" {
			t.Fatalf("初次调用和重试都应保留新上限、采样及函数工具: %s", call.body)
		}
	}
}

func TestOfficialOpenAIResponsesAndChatFallback(t *testing.T) {
	cfg := simpleChatConfig()
	cfg.Models[0].Keys[0].BaseURL = "https://api.openai.com"
	cfg.Models[0].Keys[0].UpstreamModel = "gpt-5.4"
	cfg.ReasoningEffortByModel = map[string]string{"vendor-model": "high"}
	env := newTestEnv(t, cfg, Options{})
	if err := env.pool.UpdateNativeEndpoint("https://api.openai.com", true, "v1/responses", "test"); err != nil {
		t.Fatal(err)
	}
	env.route("/v1/responses", jsonStep(501, `{"error":{"message":"unsupported"}}`))
	env.route("/v1/chat/completions", jsonStep(200, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
	resp := env.request(http.MethodPost, "responses", `{"model":"vendor-model","input":"hello","max_tokens":256,
		"reasoning":{"effort":"none","summary":"auto"},"temperature":0,"include":["message.output_text.logprobs","reasoning.encrypted_content"]}`, nil)
	if resp.Code != 200 || len(env.transport.calls) != 2 {
		t.Fatalf("status=%d calls=%v", resp.Code, describeUpstreams(env.transport.calls))
	}
	r := mustParseCanonical(t, env.transport.calls[0].body)
	if n, _ := r.Lookup("max_output_tokens").AsInt(); n != 256 || r.Lookup("max_tokens") != nil || r.Lookup("input").StringValue() != "hello" ||
		r.Lookup("reasoning_effort") != nil || r.Lookup("reasoning").Lookup("effort").StringValue() != "high" || r.Lookup("reasoning").Lookup("summary").StringValue() != "auto" ||
		r.Lookup("temperature") != nil || r.Lookup("include").Len() != 1 || r.Lookup("include").Index(0).StringValue() != "reasoning.encrypted_content" {
		t.Fatalf("原生 Responses 参数错误: %s", env.transport.calls[0].body)
	}
	chat := mustParseCanonical(t, env.transport.calls[1].body)
	if n, _ := chat.Lookup("max_completion_tokens").AsInt(); n != 256 || chat.Lookup("max_tokens") != nil || chat.Lookup("max_output_tokens") != nil ||
		chat.Lookup("messages").Len() != 1 || chat.Lookup("temperature") != nil || chat.Lookup("reasoning_effort").StringValue() != "high" {
		t.Fatalf("回退 Chat 参数错误: %s", env.transport.calls[1].body)
	}
}

func TestOfficialOpenAITaskLimit(t *testing.T) {
	cfg := simpleChatConfig()
	cfg.Models[0].Keys[0].BaseURL = "https://api.openai.com"
	cfg.Models[0].Keys[0].UpstreamModel = "gpt-5.4"
	cfg.Tasks = []config.TaskConfig{{Name: "TASK_X", Model: "vendor-model", Params: taskParamsValue(t, `{"max_tokens":32,"temperature":0}`)}}
	env := newTestEnv(t, cfg, Options{})
	resp := env.request(http.MethodPost, "chat/completions", `{"model":"TASK_X","messages":[],"max_completion_tokens":100}`, nil)
	if resp.Code != 400 || !strings.Contains(resp.Body.String(), "max_completion_tokens") || len(env.transport.calls) != 0 {
		t.Fatalf("不能绕过固定上限: status=%d body=%s", resp.Code, resp.Body.String())
	}
	resp = env.request(http.MethodPost, "responses", `{"model":"TASK_X","input":"hello","max_completion_tokens":100}`, nil)
	if resp.Code != 400 || !strings.Contains(resp.Body.String(), "max_completion_tokens") || len(env.transport.calls) != 0 {
		t.Fatalf("冲突请求不应触发原生探测: status=%d calls=%v", resp.Code, describeUpstreams(env.transport.calls))
	}
	env.route("/v1/chat/completions", jsonStep(200, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
	resp = env.request(http.MethodPost, "chat/completions", `{"model":"TASK_X","messages":[]}`, nil)
	if resp.Code != 200 || len(env.transport.calls) != 1 {
		t.Fatalf("status=%d calls=%v", resp.Code, describeUpstreams(env.transport.calls))
	}
	body := mustParseCanonical(t, env.transport.calls[0].body)
	if n, _ := body.Lookup("max_completion_tokens").AsInt(); n != 32 || body.Lookup("max_tokens") != nil || body.Lookup("temperature") == nil {
		t.Fatalf("GPT-5.4 默认不推理，应保留任务温度并转换上限: %s", env.transport.calls[0].body)
	}
}
