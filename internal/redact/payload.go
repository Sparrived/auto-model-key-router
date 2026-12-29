package redact

import (
	"strings"

	"github.com/Sparrived/auto-model-key-router/internal/canonical"
)

// applyRoot 处理四种协议共有的顶层结构。
//
// 只认文本载体：Chat / Anthropic 的 messages、Responses 的 input 与 instructions、
// Anthropic 的 system、Gemini 的 contents 与 systemInstruction，以及旧版补全的
// prompt。顶层其余键（tools、tool_choice、model、metadata、签名等）一律跳过，
// 既不改工具定义，也不去猜未知字段。
func (s *Scanner) applyRoot(root *canonical.Value) {
	s.applyTextField(root, "instructions")
	s.applyTextField(root, "system")
	s.applyTextField(root, "prompt")
	s.applyTextField(root, "query")
	s.applyTextField(root, "input")
	s.applySystemInstruction(root.Lookup("systemInstruction"))
	s.applySystemInstruction(root.Lookup("system_instruction"))
	s.applyMessages(root.Lookup("messages"))
	s.applyMessages(root.Lookup("contents"))
}

// applyTextField 处理「字符串或内容块数组」形态的顶层字段。
func (s *Scanner) applyTextField(parent *canonical.Value, key string) {
	child, ok := parent.LookupOK(key)
	if !ok {
		return
	}
	switch {
	case child.IsString():
		s.replaceString(child)
	case child.IsArray():
		s.applyParts(child)
	case child.IsObject():
		s.applySystemInstruction(child)
	}
}

// applySystemInstruction 处理系统指令：字符串、内容块数组，或 Gemini 的 {parts: [...]}。
func (s *Scanner) applySystemInstruction(v *canonical.Value) {
	if v == nil {
		return
	}
	switch {
	case v.IsString():
		s.replaceString(v)
	case v.IsArray():
		s.applyParts(v)
	case v.IsObject():
		if parts, ok := v.LookupOK("parts"); ok && parts.IsArray() {
			s.applyParts(parts)
		}
	}
}

// applyMessages 处理消息数组（Chat / Anthropic 的 messages、Gemini 的 contents）。
func (s *Scanner) applyMessages(v *canonical.Value) {
	if !v.IsArray() {
		return
	}
	for _, msg := range v.Items() {
		s.applyMessage(msg)
	}
}

// applyMessage 处理单条消息：正文、工具调用参数，以及 Gemini 的 parts。
// role、name、tool_call_id、id 等控制字段不动。
func (s *Scanner) applyMessage(msg *canonical.Value) {
	if msg == nil {
		return
	}
	if msg.IsString() {
		s.replaceString(msg)
		return
	}
	if !msg.IsObject() || signedPart(msg) {
		return
	}
	// DeepSeek 等客户端会把未签名的历史推理连同正文一起发回。
	// Responses 兼容输入可以用 text 代替 content。
	s.replaceField(msg, "text")
	s.applyTextField(msg, "reasoning_content")
	if content, ok := msg.LookupOK("content"); ok {
		role := msg.Lookup("role").StringValue()
		if content.IsString() && (role == "tool" || role == "function") {
			s.applyJSONString(content)
		} else {
			s.applyContent(content)
		}
	}
	if calls, ok := msg.LookupOK("tool_calls"); ok && calls.IsArray() {
		for _, call := range calls.Items() {
			s.applyToolCall(call)
		}
	}
	s.applyToolCall(msg.Lookup("function_call"))
	if parts, ok := msg.LookupOK("parts"); ok && parts.IsArray() {
		s.applyParts(parts)
	}
}

// applyContent 处理消息正文：字符串或内容块数组。
func (s *Scanner) applyContent(v *canonical.Value) {
	switch {
	case v.IsString():
		s.replaceString(v)
	case v.IsArray():
		s.applyParts(v)
	}
}

// 仅将同一段正文中连续的无签名文本视为一个检测单元。不能跨消息、
// 媒体、工具调用或签名块拼接，否则会把不同语义的字段误合并。
func (s *Scanner) applyParts(v *canonical.Value) {
	var run []*canonical.Value
	for _, part := range v.Items() {
		if s.err != nil {
			return
		}
		if part.IsString() {
			run = append(run, part)
			continue
		}
		if part.IsObject() && !signedPart(part) && part.Lookup("text").IsString() {
			switch part.Lookup("type").StringValue() {
			case "":
				// 裸 text 可以与相邻块拼接；省略 type 的消息还需要逐字段检查。
				if part.Lookup("role") != nil || part.Lookup("content") != nil || part.Lookup("reasoning_content") != nil || part.Lookup("tool_calls") != nil {
					break
				}
				fallthrough
			case "text", "input_text", "output_text", "summary_text", "reasoning_text":
				run = append(run, part.Lookup("text"))
				continue
			}
		}
		s.scanRun(run)
		run = run[:0]
		s.applyContentPart(part)
	}
	s.scanRun(run)
}

// applyContentPart 按内容块类型分派，同时覆盖 Chat、Responses 与 Anthropic 的块。
func (s *Scanner) applyContentPart(part *canonical.Value) {
	if part == nil {
		return
	}
	if part.IsString() {
		s.replaceString(part)
		return
	}
	if !part.IsObject() || signedPart(part) {
		return
	}
	typ, _ := part.Lookup("type").AsString()
	switch typ {

	case "tool_use": // Anthropic 的工具调用：参数是嵌套对象
		s.applyGeneric(part.Lookup("input"))
	case "tool_result": // 历史工具结果：正文可能又是内容块数组
		if content, ok := part.LookupOK("content"); ok {
			if content.IsString() {
				s.applyJSONString(content)
			} else {
				s.applyContent(content)
			}
		}
	case "function_call": // Responses 的工具调用：参数是 JSON 字符串
		s.applyJSONField(part, "arguments")
	case "function_call_output": // Responses 的工具结果
		if out, ok := part.LookupOK("output"); ok {
			switch {
			case out.IsString():
				s.applyJSONString(out)
			case out.IsArray():
				s.applyParts(out)
			}
		}
	case "thinking": // 已签名块在入口整体跳过
		s.replaceField(part, "thinking")
	case "message": // Responses 输入项
		s.applyMessage(part)
	case "reasoning": // 只改摘要文本，encrypted_content 不动
		s.applyContent(part.Lookup("content"))
		if summary, ok := part.LookupOK("summary"); ok && summary.IsArray() {
			s.applyParts(summary)
		}
	case "":
		// Responses 允许省略 type，仅有 role + content。
		s.applyMessage(part)
		s.applyGeminiPart(part)
	}
}

// applyGeminiPart 处理函数参数和结果；同级 text 已在消息或相邻文本块中处理。
// inlineData、fileData、thoughtSignature 等不动。
func (s *Scanner) applyGeminiPart(part *canonical.Value) {
	if part == nil || !part.IsObject() || signedPart(part) {
		return
	}
	s.applyGeneric(part.Lookup("functionCall").Lookup("args"))
	s.applyGeneric(part.Lookup("function_call").Lookup("args"))
	s.applyGeneric(part.Lookup("functionResponse").Lookup("response"))
	s.applyGeneric(part.Lookup("function_response").Lookup("response"))
}

// applyToolCall 处理工具调用：function.arguments（Chat）或 arguments（旧版 / Responses）。
func (s *Scanner) applyToolCall(call *canonical.Value) {
	if call == nil || !call.IsObject() || signedPart(call) {
		return
	}
	if fn := call.Lookup("function"); fn != nil {
		s.applyJSONField(fn, "arguments")
	}
	s.applyJSONField(call, "arguments")
}

// applyJSONField 处理值为 JSON 字符串的字段（工具参数）。
func (s *Scanner) applyJSONField(parent *canonical.Value, key string) {
	v, ok := parent.LookupOK(key)
	if !ok {
		return
	}
	if v.IsString() {
		s.applyJSONString(v)
	} else {
		s.applyGeneric(v)
	}
}

// applyJSONString 处理「内容可能是 JSON 的字符串」：工具参数与工具结果。
//
// 只改内层字符串值，工具历史的其他字节属于模型已经见过的缓存前缀。
func (s *Scanner) applyJSONString(v *canonical.Value) {
	next, ok := canonical.RewriteStringValues(v.Str, func(root *canonical.Value, overwritten []canonical.ObjectPair) {
		// 即使末项干净，被后续同名键覆盖的旧值也会出现在原始请求中。
		for _, field := range overwritten {
			s.applyGeneric(canonical.NewObjectOf(field))
		}
		s.applyGeneric(root)
	})
	if ok {
		v.Str = next
	} else {
		s.replaceString(v)
	}
}

// applyGeneric 递归改写任意 JSON 里的字符串叶子（工具参数、函数响应）。
// 键名不改；明显的多媒体字段与内嵌 data URI 不动。
func (s *Scanner) applyGeneric(v *canonical.Value) {
	if v == nil {
		return
	}
	switch {
	case v.IsString():
		s.replaceString(v)
	case v.IsArray():
		for _, item := range v.Arr {
			s.applyGeneric(item)
		}
	case v.IsObject():
		for _, key := range v.Obj.Keys() {
			child, _ := v.Obj.Get(key)
			if child == nil || isMediaKey(key) {
				continue
			}
			// 单独扫描参数字符串会丢掉 password 等键名提供的语义。
			if child.IsString() && child.Str != "" {
				if category := s.fieldCategory(key, child.Str); category != "" && !s.exempt(child.Str) {
					if s.total >= maxMatches {
						s.err = errTooMany
						return
					}
					child.Str = s.placeholder(child.Str, child.Str, false, category)
					s.counts[category]++
					s.total++
					continue
				}
			}
			s.applyGeneric(child)
		}
	}
}

func signedPart(v *canonical.Value) bool {
	return v.Lookup("signature") != nil || v.Lookup("thoughtSignature") != nil || v.Lookup("thought_signature") != nil
}

// mediaKeys 是工具参数里存放二进制内容的字段名，值不改。
var mediaKeys = map[string]struct{}{
	"image": {}, "image_url": {}, "imageurl": {}, "inlinedata": {}, "inline_data": {},
	"b64_json": {}, "base64": {}, "mimetype": {}, "mime_type": {},
}

func isMediaKey(key string) bool {
	_, ok := mediaKeys[strings.ToLower(key)]
	return ok
}

func (s *Scanner) replaceString(v *canonical.Value) {
	if v == nil || !v.IsString() {
		return
	}
	v.Str = s.scan(v.Str)
}

func (s *Scanner) replaceField(parent *canonical.Value, key string) {
	if v, ok := parent.LookupOK(key); ok {
		s.replaceString(v)
	}
}
