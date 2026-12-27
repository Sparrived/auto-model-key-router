// Package generation 只观察上游正文增量，不保存内容，也不参与协议转换和用量结算。
package generation

import (
	"strings"

	"github.com/Sparrived/auto-model-key-router/internal/canonical"
)

// Sample 属于单次上游尝试。事件数与 Token 数没有一一对应关系。
type Sample struct {
	FirstMS, LastMS, Events int64
	FirstBytes, TextBytes   int64
	Tools, Other            bool
}

// 同一次读取可能带来多个增量。它们共享到达时刻，不能拿逐个写出的时间差测速。
func (s *Sample) text(at int64, v *canonical.Value) {
	if !v.IsString() || strings.TrimSpace(v.Str) == "" {
		return
	}
	if s.Events == 0 {
		s.FirstMS = at
	}
	s.LastMS = at
	s.Events++
	s.TextBytes += int64(len(v.Str))
	if at == s.FirstMS {
		s.FirstBytes = s.TextBytes
	}
}

func (s *Sample) part(at int64, part *canonical.Value, delta bool) {
	kind, _ := part.Lookup("type").AsString()
	switch kind {
	case "text", "output_text", "text_delta":
		if delta {
			s.text(at, part.Lookup("text"))
		}
	case "tool_use", "server_tool_use", "input_json_delta", "function_call", "custom_tool_call":
		s.Tools = true
	case "thinking", "thinking_delta", "signature_delta", "redacted_thinking", "reasoning", "citations_delta":
		// 推理不计入正文时间；用量中有明确拆分时仍然可估正文速度。
	case "message":
		for _, item := range part.Lookup("content").Items() {
			s.part(at, item, false)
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
		if d.Lookup("tool_calls").Truthy() || d.Lookup("function_call").Truthy() || finish == "tool_calls" || finish == "function_call" {
			s.Tools = true
		}
		if d.Lookup("audio").Truthy() || d.Lookup("images").Truthy() || d.Lookup("refusal").Truthy() || finish == "content_filter" {
			s.Other = true
		}
		content := d.Lookup("content")
		if delta {
			s.text(at, content)
		}
		for _, part := range content.Items() {
			s.part(at, part, delta)
		}
	}
	switch kind {
	case "response.output_text.delta":
		s.text(at, p.Lookup("delta"))
	case "response.function_call_arguments.delta", "response.function_call_arguments.done", "response.custom_tool_call_input.delta":
		s.Tools = true
	case "response.refusal.delta", "response.audio.delta":
		s.Other = true
	case "response.output_item.added", "response.output_item.done":
		s.part(at, p.Lookup("item"), false)
	case "response.content_part.added", "response.content_part.done":
		s.part(at, p.Lookup("part"), false)
	case "response.completed":
		for _, item := range p.Lookup("response").Lookup("output").Items() {
			s.part(at, item, false)
		}
	case "content_block_start":
		s.part(at, p.Lookup("content_block"), true)
	case "content_block_delta":
		s.part(at, p.Lookup("delta"), true)
	case "message_delta":
		if p.Lookup("delta").Lookup("stop_reason").StringValue() == "tool_use" {
			s.Tools = true
		}
	}
}

// ObserveGemini 只观察已转换的帧，思考片段即使返回给客户端也不算正文。
func (s *Sample) ObserveGemini(at int64, frame *canonical.Value) {
	for _, candidate := range frame.Lookup("candidates").Items() {
		for _, part := range candidate.Lookup("content").Lookup("parts").Items() {
			if part.Lookup("functionCall").IsObject() {
				s.Tools = true
			} else if !part.Lookup("text").IsString() {
				s.Other = true
			} else if !part.Lookup("thought").Truthy() {
				s.text(at, part.Lookup("text"))
			}
		}
	}
}
