package proxysupport

import (
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/Sparrived/auto-model-key-router/internal/canonical"
)

// OpenAIEndpoint 表示本次实际请求的官方端点，空值不做适配。仅凭协议或模型名
// 不能区分 OpenAI 和第三方兼容服务，同一次请求换 Key 后目标也可能不同。
type OpenAIEndpoint string

const (
	OpenAIChat      OpenAIEndpoint = "/v1/chat/completions"
	OpenAIResponses OpenAIEndpoint = "/v1/responses"
)

func OfficialOpenAIEndpoint(target string) OpenAIEndpoint {
	u, err := url.Parse(target)
	if err != nil || u.Scheme != "https" || u.User != nil ||
		(!strings.EqualFold(u.Host, "api.openai.com") && !strings.EqualFold(u.Host, "api.openai.com:443")) {
		return ""
	}
	switch path := OpenAIEndpoint(u.EscapedPath()); path {
	case OpenAIChat, OpenAIResponses:
		return path
	}
	return ""
}

var openAISnapshot = regexp.MustCompile(`-\d{4}-\d{2}-\d{2}$`)

// 同一代模型也可能有不同的默认推理强度。只对已知模型和它们的日期快照
// 过滤采样参数，不猜测新型号的能力，更不为保留采样参数而关闭推理。
func openAIRejectsSampling(model, effort string) bool {
	switch model {
	case "gpt-5.1", "gpt-5.2", "gpt-5.4", "gpt-5.4-mini", "gpt-5.4-nano":
		return effort != "" && effort != "none"
	case "gpt-5.5", "gpt-5.6", "gpt-5.6-sol", "gpt-5.6-terra", "gpt-5.6-luna",
		"gpt-6-luna", "gpt-6-sol", "gpt-6.1-terra":
		return effort != "none"
	case "o1", "o1-mini", "o1-preview", "o1-pro", "o3", "o3-mini", "o3-pro", "o4-mini",
		"gpt-5", "gpt-5-mini", "gpt-5-nano", "gpt-5-pro", "gpt-5.2-pro", "gpt-5.4-pro", "gpt-5.5-pro",
		"gpt-6-astra", "gpt-6.1-sol", "gpt-6.2-sol", "gpt-6.2-astra", "gpt-6.3-astra":
		return true
	}
	return false
}

// AdaptParams 只修改合并任务参数、转换方言之后的请求副本，不能传入原始载荷。
func (api OpenAIEndpoint) AdaptParams(body *canonical.Value) {
	if api == "" {
		return
	}
	model := openAISnapshot.ReplaceAllString(body.Lookup("model").StringValue(), "")
	effort := body.Lookup("reasoning_effort")
	switch api {
	case OpenAIChat:
		moveOpenAILimit(body, "max_tokens", "max_completion_tokens")
		switch model {
		case "gpt-6-luna", "gpt-6.3-astra", "o3", "o4-mini":
			body.DeleteKey("stop")
		}
	case OpenAIResponses:
		moveOpenAILimit(body, "max_completion_tokens", "max_output_tokens")
		moveOpenAILimit(body, "max_tokens", "max_output_tokens")
		body.DeleteKey("stop")
		body.DeleteKey("stop_sequences")
		reasoning := body.Lookup("reasoning")
		if !effort.IsNull() {
			if !reasoning.IsObject() {
				reasoning = canonical.NewObject()
				body.SetKey("reasoning", reasoning)
			}
			reasoning.SetKey("effort", effort)
		}
		body.DeleteKey("reasoning_effort")
		effort = reasoning.Lookup("effort")
	}
	if !openAIRejectsSampling(model, effort.StringValue()) {
		return
	}
	// https://developers.openai.com/api/docs/guides/deployment-checklist
	for _, key := range []string{"temperature", "top_p", "top_logprobs", "logprobs"} {
		body.DeleteKey(key)
	}
	if include := body.Lookup("include"); api == OpenAIResponses && include.IsArray() {
		include.Arr = slices.DeleteFunc(include.Arr, func(item *canonical.Value) bool {
			return item.StringValue() == "message.output_text.logprobs"
		})
	}
}

// 新旧字段并存时只保留目标端点自己的字段，不改变客户端指定的预算。
func moveOpenAILimit(body *canonical.Value, from, to string) {
	if limit, ok := body.LookupOK(from); ok {
		if _, exists := body.LookupOK(to); !exists {
			body.SetKey(to, limit)
		}
		body.DeleteKey(from)
	}
}
