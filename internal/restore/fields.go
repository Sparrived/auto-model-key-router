package restore

import (
	"strconv"

	"github.com/Sparrived/auto-model-key-router/internal/canonical"
)

// maxWrapDepth 是包装对象（response / message）的递归上限，防御异常嵌套。
const maxWrapDepth = 4

// textField 是一个允许还原的文本字段。
type textField struct {
	// channel 是增量字段的通道标识；同一通道的增量文本按到达顺序首尾相接。
	channel string
	// value 指向 JSON 里的字符串节点，还原时原地改写。
	value *canonical.Value
	// stream 标记该字段是增量字段：占位符可能跨事件，需要按通道拼接后再还原。
	stream bool
	// argument 表示工具参数。它可能是原生对象，或跨事件拼接后才能解码的内层 JSON。
	argument bool
	// resolved 标记增量字段是否已经完成还原（跨事件拼接或收尾时置位）。
	resolved bool
	// owner 指向字段所属事件，用于标记需要重新序列化。
	owner *sseEvent
}

// 入口统一排除用户/工具回显、错误信封与签名块。只处理协议定义的工具参数字段。
func eligible(v *canonical.Value) bool {
	if !v.IsObject() || v.Lookup("signature") != nil || v.Lookup("thoughtSignature") != nil || v.Lookup("thought_signature") != nil || v.Lookup("error").Truthy() {
		return false
	}
	if role := v.Lookup("role").StringValue(); role != "" && role != "assistant" && role != "model" {
		return false
	}
	switch v.Lookup("type").StringValue() {
	case "error", "response.failed", "response.incomplete", "reasoning", "thinking", "redacted_thinking":
		return false
	}
	status := v.Lookup("status").StringValue()
	return status != "failed" && status != "incomplete" && !v.Lookup("thought").Truthy()
}

func visible(v *canonical.Value) bool {
	if !eligible(v) {
		return false
	}
	typ := v.Lookup("type").StringValue()
	return typ != "function_call" && typ != "tool_use"
}

func channelIndex(v *canonical.Value, fallback int) string {
	if n, ok := v.Lookup("index").AsInt(); ok {
		return strconv.FormatInt(n, 10)
	}
	return strconv.Itoa(fallback)
}

// collectFields 收集 root 里允许还原的文本字段。
func collectFields(root *canonical.Value) []*textField {
	var out []*textField
	collectInto(root, &out, 0)
	return out
}

// collectInto 先解开包装对象（Responses 事件的 response、Anthropic 事件的 message），
// 再按协议形态收集白名单字段。
func collectInto(v *canonical.Value, out *[]*textField, depth int) {
	if !visible(v) || depth > maxWrapDepth {
		return
	}
	if r := v.Lookup("response"); r.IsObject() {
		collectInto(r, out, depth+1)
	}
	if m := v.Lookup("message"); m.IsObject() {
		collectInto(m, out, depth+1)
	}
	collectGemini(v, out)
	collectChat(v, out)
	collectResponses(v, out)
	collectAnthropic(v, out)
	collectStreamEvents(v, out)
	collectToolFields(v, out)
}

// collectGemini 处理 Gemini 形态：candidates[].content.parts[].text。
//
// 这里只处理正文，跳过思考和签名，工具参数在 collectToolFields 中处理。
func collectGemini(v *canonical.Value, out *[]*textField) {
	candidates := v.Lookup("candidates")
	if !candidates.IsArray() {
		return
	}
	for i, cand := range candidates.Items() {
		if !visible(cand) || !visible(cand.Lookup("content")) {
			continue
		}
		parts := cand.Lookup("content").Lookup("parts")
		if !parts.IsArray() {
			continue
		}
		for j, part := range parts.Items() {
			if !visible(part) {
				continue
			}
			if thought, ok := part.Lookup("thought").AsBool(); ok && thought {
				continue
			}
			txt := part.Lookup("text")
			if !txt.IsString() {
				continue
			}
			*out = append(*out, &textField{
				channel: "gemini|" + channelIndex(cand, i) + "|" + strconv.Itoa(j),
				value:   txt,
				stream:  true,
			})
		}
	}
}

// collectChat 处理 OpenAI Chat 形态：choices[].message.content 与 choices[].delta.content。
//
// tool_calls 参数、reasoning_content、refusal 一律跳过。
func collectChat(v *canonical.Value, out *[]*textField) {
	choices := v.Lookup("choices")
	if !choices.IsArray() {
		return
	}
	for i, choice := range choices.Items() {
		if !visible(choice) {
			continue
		}
		if msg := choice.Lookup("message"); visible(msg) {
			if txt := msg.Lookup("content"); txt.IsString() {
				*out = append(*out, &textField{value: txt})
			}
		}
		if delta := choice.Lookup("delta"); visible(delta) {
			if txt := delta.Lookup("content"); txt.IsString() {
				*out = append(*out, &textField{
					channel: "chat|" + channelIndex(choice, i),
					value:   txt,
					stream:  true,
				})
			}
		}
	}
}

// collectResponses 处理 OpenAI Responses 形态：output[].content[].text 与顶层 output_text。
//
// 只接受 type 为 output_text 的内容块；function_call 参数、reasoning 摘要与
// 加密内容一律跳过。
func collectResponses(v *canonical.Value, out *[]*textField) {
	if txt := v.Lookup("output_text"); txt.IsString() {
		*out = append(*out, &textField{value: txt})
	}
	items := v.Lookup("output")
	if !items.IsArray() {
		return
	}
	for _, item := range items.Items() {
		collectResponsesItem(item, out)
	}
}

// collectResponsesItem 处理单个 Responses 输出项。
func collectResponsesItem(item *canonical.Value, out *[]*textField) {
	if !visible(item) {
		return
	}
	if typ, ok := item.Lookup("type").AsString(); ok && typ != "" && typ != "message" {
		return
	}
	content := item.Lookup("content")
	if !content.IsArray() {
		return
	}
	for _, part := range content.Items() {
		collectResponsesPart(part, out)
	}
}

// collectResponsesPart 处理单个 Responses 内容块。
func collectResponsesPart(part *canonical.Value, out *[]*textField) {
	if !visible(part) {
		return
	}
	if typ, _ := part.Lookup("type").AsString(); typ != "output_text" {
		return
	}
	if txt := part.Lookup("text"); txt.IsString() {
		*out = append(*out, &textField{value: txt})
	}
}

// collectAnthropic 处理 Anthropic Messages 形态：content[] 里 type 为 text 的块。
//
// thinking、signature、redacted_thinking、tool_use 的 input 一律跳过。
func collectAnthropic(v *canonical.Value, out *[]*textField) {
	blocks := v.Lookup("content")
	if !blocks.IsArray() {
		return
	}
	for _, block := range blocks.Items() {
		if !visible(block) {
			continue
		}
		if typ, _ := block.Lookup("type").AsString(); typ != "text" {
			continue
		}
		if txt := block.Lookup("text"); txt.IsString() {
			*out = append(*out, &textField{value: txt})
		}
	}
}

// collectStreamEvents 处理带 type 的增量事件。
//
// 只还原文本增量：Anthropic 的 text_delta 与 Responses 的 output_text.delta。
// 工具参数增量另行处理；签名增量、思考增量与错误事件原样保留。
func collectStreamEvents(v *canonical.Value, out *[]*textField) {
	typ, ok := v.Lookup("type").AsString()
	if !ok {
		return
	}
	switch typ {
	case "content_block_delta":
		delta := v.Lookup("delta")
		if !visible(delta) {
			return
		}
		if dt, _ := delta.Lookup("type").AsString(); dt != "text_delta" {
			return
		}
		if txt := delta.Lookup("text"); txt.IsString() {
			*out = append(*out, &textField{
				channel: "anthropic|" + indexKey(v, "index"),
				value:   txt,
				stream:  true,
			})
		}
	case "content_block_start":
		block := v.Lookup("content_block")
		if !visible(block) {
			return
		}
		if bt, _ := block.Lookup("type").AsString(); bt != "text" {
			return
		}
		if txt := block.Lookup("text"); txt.IsString() {
			*out = append(*out, &textField{value: txt, stream: true, channel: "anthropic|" + indexKey(v, "index")})
		}
	case "response.output_text.delta":
		if txt := v.Lookup("delta"); txt.IsString() {
			*out = append(*out, &textField{
				channel: responsesChannel(v),
				value:   txt,
				stream:  true,
			})
		}
	case "response.output_text.done":
		if txt := v.Lookup("text"); txt.IsString() {
			*out = append(*out, &textField{value: txt})
		}
	case "response.content_part.added", "response.content_part.done":
		collectResponsesPart(v.Lookup("part"), out)
	case "response.output_item.added", "response.output_item.done":
		collectResponsesItem(v.Lookup("item"), out)
	}
}

// indexKey 取整数型下标字段的字符串形式，缺失时退化为 "0"。
func indexKey(v *canonical.Value, key string) string {
	if n, ok := v.Lookup(key).AsInt(); ok {
		return strconv.FormatInt(n, 10)
	}
	return "0"
}

// responsesChannel 生成 Responses 文本增量的通道标识。
func responsesChannel(v *canonical.Value) string {
	itemID := ""
	if s, ok := v.Lookup("item_id").AsString(); ok {
		itemID = s
	}
	return "responses|" + itemID + "|" + indexKey(v, "output_index") + "|" + indexKey(v, "content_index")
}
