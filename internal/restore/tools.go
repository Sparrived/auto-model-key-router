package restore

import (
	"encoding/json"
	"strings"

	"github.com/Sparrived/auto-model-key-router/internal/canonical"
)

// 工具还原只认协议定义的参数位置。工具名、调用 ID、工具结果和协议元数据不是参数。
func collectToolFields(v *canonical.Value, out *[]*textField) {
	add := func(args *canonical.Value, channel string) {
		if args.IsString() || args.IsObject() || args.IsArray() {
			*out = append(*out, &textField{value: args, argument: true, channel: channel, stream: channel != "" && args.IsString()})
		}
	}
	item := func(call *canonical.Value) {
		if !eligible(call) {
			return
		}
		switch call.Lookup("type").StringValue() {
		case "function_call":
			add(call.Lookup("arguments"), "")
		case "tool_use":
			add(call.Lookup("input"), "")
		}
	}
	for i, choice := range v.Lookup("choices").Items() {
		if !visible(choice) {
			continue
		}
		for _, field := range []string{"message", "delta"} {
			msg := choice.Lookup(field)
			if !visible(msg) {
				continue
			}
			chat := func(fn *canonical.Value, index string) {
				if !eligible(fn) {
					return
				}
				channel := ""
				if field == "delta" {
					channel = "chat-args|" + channelIndex(choice, i) + "|" + index
				}
				add(fn.Lookup("arguments"), channel)
			}
			chat(msg.Lookup("function_call"), "legacy")
			for j, call := range msg.Lookup("tool_calls").Items() {
				if eligible(call) {
					chat(call.Lookup("function"), channelIndex(call, j))
				}
			}
		}
	}
	for _, key := range []string{"output", "content"} {
		for _, call := range v.Lookup(key).Items() {
			item(call)
		}
	}
	for _, cand := range v.Lookup("candidates").Items() {
		msg := cand.Lookup("content")
		if !visible(cand) || !visible(msg) {
			continue
		}
		for _, part := range msg.Lookup("parts").Items() {
			if !visible(part) {
				continue
			}
			for _, key := range []string{"functionCall", "function_call"} {
				if fn := part.Lookup(key); eligible(fn) {
					add(fn.Lookup("args"), "")
				}
			}
		}
	}
	switch v.Lookup("type").StringValue() {
	case "response.output_item.added", "response.output_item.done":
		item(v.Lookup("item"))
	case "response.function_call_arguments.done":
		add(v.Lookup("arguments"), "")
	case "response.function_call_arguments.delta":
		add(v.Lookup("delta"), "responses-args|"+responsesChannel(v))
	case "content_block_start":
		item(v.Lookup("content_block"))
	case "content_block_delta":
		if delta := v.Lookup("delta"); visible(delta) && delta.Lookup("type").StringValue() == "input_json_delta" {
			add(delta.Lookup("partial_json"), "anthropic-args|"+indexKey(v, "index"))
		}
	}
}

// Chat/Responses 的 arguments 是 JSON 中的 JSON。先解开内层，只还原字符串值，
// 再分别编码两层，避免引号、反斜杠或换行把秘密变成额外的参数。
func (c *restoreContext) argument(v *canonical.Value) bool {
	if !v.IsString() {
		return c.argumentValues(v, 0)
	}
	if len(v.Str) > maxEventBytes || !json.Valid([]byte(v.Str)) {
		return false
	}
	changed := false
	next, ok := canonical.RewriteStringValues(v.Str, func(args *canonical.Value, _ []canonical.ObjectPair) {
		changed = c.argumentValues(args, 0)
	})
	if !ok || !changed {
		return false
	}
	v.Str = next
	return true
}

func (c *restoreContext) argumentValues(v *canonical.Value, depth int) bool {
	if depth > 64 {
		return false
	}
	changed := false
	switch {
	case v.IsString():
		if strings.Contains(v.Str, placeholderPrefix) {
			v.Str, changed = c.restoreText(v.Str)
		}
	case v.IsObject():
		for _, k := range v.Obj.Keys() {
			if c.argumentValues(v.Lookup(k), depth+1) {
				changed = true
			}
		}
	case v.IsArray():
		for _, child := range v.Items() {
			if c.argumentValues(child, depth+1) {
				changed = true
			}
		}
	}
	return changed
}
