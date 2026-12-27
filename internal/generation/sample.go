// Package generation 只观察上游正文和工具参数增量，不保存内容，也不参与协议转换和用量结算。
package generation

import (
	"strconv"
	"strings"

	"github.com/Sparrived/auto-model-key-router/internal/canonical"
)

// Window 记录增量的到达范围。事件数与 Token 数没有一一对应关系。
type Window struct {
	FirstMS, LastMS, Events int64
}

func (w *Window) add(at int64) {
	if w.Events == 0 {
		w.FirstMS = at
	}
	w.LastMS = at
	w.Events++
}

// Sample 属于单次上游尝试。首字仍指正文首字，测速窗口则覆盖正文和所有并行调用的参数。
type Sample struct {
	Text, Output            Window
	FirstBytes, OutputBytes int64
	Tools, Other            bool
	argumentSlots           map[int64]bool
}

func (s *Sample) text(at int64, v *canonical.Value) {
	if !v.IsString() || strings.TrimSpace(v.Str) == "" {
		return
	}
	s.Text.add(at)
	s.output(at, len(v.Str))
}

// 完整消息通常没有显式索引，此时按数组顺序对应流里的工具槽位。
func slot(index *canonical.Value, position int) int64 {
	if index.IsNull() {
		return int64(position)
	}
	// 不把小数或布尔值强转成另一个工具的索引。
	i, err := strconv.ParseInt(index.Num, 10, 64)
	if err != nil || i < 0 {
		return -1
	}
	return i
}

func (s *Sample) argument(at, index int64, v *canonical.Value, delta bool) {
	s.Tools = true
	if !delta {
		// 完成帧常重复整段参数，不能再次计时。某一路只有快照时，不能拿其余路的时间估算总用量。
		if v.Truthy() && !s.argumentSlots[index] {
			s.Other = true
		}
		return
	}
	if v.IsNull() || (v.IsString() && strings.TrimSpace(v.Str) == "") {
		return
	}
	// 只记见过的索引，限制异常流的内存占用；无法确认的响应仍照常转发。
	if !v.IsString() || index < 0 || (len(s.argumentSlots) >= 256 && !s.argumentSlots[index]) {
		s.Other = true
		return
	}
	if s.argumentSlots == nil {
		s.argumentSlots = make(map[int64]bool)
	}
	s.argumentSlots[index] = true
	s.output(at, len(v.Str))
}

// 同一次读取可能带来多段正文和参数，共享同一到达时刻，首批需一起扣除。
func (s *Sample) output(at int64, size int) {
	s.Output.add(at)
	s.OutputBytes += int64(size)
	if at == s.Output.FirstMS {
		s.FirstBytes = s.OutputBytes
	}
}

func (s *Sample) part(at, index int64, part *canonical.Value, delta bool) {
	kind, _ := part.Lookup("type").AsString()
	switch kind {
	case "text", "output_text", "text_delta":
		if delta {
			s.text(at, part.Lookup("text"))
		}
	case "input_json_delta":
		s.argument(at, index, part.Lookup("partial_json"), delta)
	case "tool_use", "custom_tool_call":
		s.argument(at, index, part.Lookup("input"), false)
	case "function_call":
		s.argument(at, index, part.Lookup("arguments"), false)
	case "server_tool_use":
		s.Tools, s.Other = true, true // 服务端执行可能夹在两段输出之间，无法分离等待时间。
	case "thinking", "thinking_delta", "signature_delta", "redacted_thinking", "reasoning", "citations_delta":
		// 推理不作为输出起止点；用量中有明确拆分时仍然可估生成速度。
	case "message":
		for i, item := range part.Lookup("content").Items() {
			s.part(at, int64(i), item, false)
		}
	default:
		s.Other = true
	}
}

// Observe 复用 SSE 已解析的事件。完整消息和结束帧只检查是否混有工具或媒体，不能重复计时。
func (s *Sample) Observe(at int64, kind string, p *canonical.Value) {
	if !p.IsObject() {
		return
	}
	choices := p.Lookup("choices").Items()
	for _, choice := range choices {
		if choice.Lookup("index").Truthy() || len(choices) > 1 {
			s.Other = true // 多个候选共享一次用量，不能用合计值估算单路速度。
		}
		d := choice.Lookup("delta")
		delta := d.IsObject()
		if !delta {
			d = choice.Lookup("message")
		}
		finish, _ := choice.Lookup("finish_reason").AsString()
		calls, legacy := d.Lookup("tool_calls"), d.Lookup("function_call")
		if calls.Truthy() || legacy.Truthy() || finish == "tool_calls" || finish == "function_call" {
			s.Tools = true
		}
		if d.Lookup("audio").Truthy() || d.Lookup("images").Truthy() || d.Lookup("refusal").Truthy() || finish == "content_filter" {
			s.Other = true
		}
		content := d.Lookup("content")
		if delta {
			s.text(at, content)
		}
		// 兼容上游同时提供新旧字段时以新字段为准。
		if !calls.IsNull() && !calls.IsArray() {
			s.Other = true
		}
		for i, call := range calls.Items() {
			args := call.Lookup("function").Lookup("arguments")
			if custom := call.Lookup("custom"); custom.IsObject() {
				args = custom.Lookup("input")
			}
			s.argument(at, slot(call.Lookup("index"), i), args, delta)
		}
		if !calls.Truthy() && legacy.IsObject() {
			s.argument(at, 0, legacy.Lookup("arguments"), delta)
		}
		for i, part := range content.Items() {
			s.part(at, int64(i), part, delta)
		}
	}
	switch kind {
	case "response.output_text.delta":
		s.text(at, p.Lookup("delta"))
	case "response.function_call_arguments.delta", "response.custom_tool_call_input.delta":
		s.argument(at, slot(p.Lookup("output_index"), 0), p.Lookup("delta"), true)
	case "response.function_call_arguments.done":
		s.argument(at, slot(p.Lookup("output_index"), 0), p.Lookup("arguments"), false)
	case "response.custom_tool_call_input.done":
		s.argument(at, slot(p.Lookup("output_index"), 0), p.Lookup("input"), false)
	case "response.refusal.delta", "response.audio.delta":
		s.Other = true
	case "response.output_item.added", "response.output_item.done":
		s.part(at, slot(p.Lookup("output_index"), 0), p.Lookup("item"), false)
	case "response.content_part.added", "response.content_part.done":
		s.part(at, slot(p.Lookup("output_index"), 0), p.Lookup("part"), false)
	case "response.completed":
		for i, item := range p.Lookup("response").Lookup("output").Items() {
			s.part(at, int64(i), item, false)
		}
	case "content_block_start":
		s.part(at, slot(p.Lookup("index"), 0), p.Lookup("content_block"), true)
	case "content_block_delta":
		s.part(at, slot(p.Lookup("index"), 0), p.Lookup("delta"), true)
	case "message_delta":
		if p.Lookup("delta").Lookup("stop_reason").StringValue() == "tool_use" {
			s.Tools = true
		}
	}
}
