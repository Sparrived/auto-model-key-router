// Package restore 把脱敏占位符还原成原始凭据。
//
// 遮蔽后自动还原 Chat、Responses、Anthropic、Gemini 的普通助手正文和工具参数值。
// 识别出的链接、签名块、思考内容、错误对象、协议元数据和未知占位符不回填。
//
// 占位符格式固定为 {{AMKR_ + 32 位小写十六进制 + }}，总长 41。
//
// 两个入口：
//
//   - JSON：还原完整（非流式）响应体；
//   - Stream：还原已完成协议转换的 SSE 流，占位符允许被任意分块切开，也可以跨
//     多个增量事件。
//
// 明文只来自调用方提供的映射，本包不保留任何全局明文表；
// 任何解析或还原失败都退回「原样输出」，绝不会因为尽力还原而吐出多余明文。
package restore

import (
	"strings"

	"github.com/Sparrived/auto-model-key-router/internal/canonical"
)

const (
	// placeholderPrefix 是占位符固定前缀。
	placeholderPrefix = "{{AMKR_"
	// placeholderHexLen 是占位符里十六进制摘要的长度。
	placeholderHexLen = 32
	// placeholderLen 是占位符总长度（前缀 7 + 摘要 32 + 结尾 2）。
	placeholderLen = len(placeholderPrefix) + placeholderHexLen + 2
)

// isLowerHex 报告字节是否是小写十六进制字符。
func isLowerHex(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')
}

// placeholderEnd 校验 s[start:] 开头是否为完整占位符，返回其结束偏移。
func placeholderEnd(s string, start int) (int, bool) {
	end := start + placeholderLen
	if end > len(s) || !strings.HasPrefix(s[start:], placeholderPrefix) {
		return 0, false
	}
	hexStart := start + len(placeholderPrefix)
	for i := hexStart; i < hexStart+placeholderHexLen; i++ {
		if !isLowerHex(s[i]) {
			return 0, false
		}
	}
	if s[end-2] != '}' || s[end-1] != '}' {
		return 0, false
	}
	return end, true
}

// isPlaceholderPrefix 报告 p 是否是占位符模板的真前缀（长度小于完整长度）。
func isPlaceholderPrefix(p string) bool {
	if len(p) == 0 || len(p) >= placeholderLen {
		return false
	}
	for i := 0; i < len(p); i++ {
		switch {
		case i < len(placeholderPrefix):
			if p[i] != placeholderPrefix[i] {
				return false
			}
		case i < len(placeholderPrefix)+placeholderHexLen:
			if !isLowerHex(p[i]) {
				return false
			}
		default:
			if p[i] != '}' {
				return false
			}
		}
	}
	return true
}

// viablePrefixLen 返回 s 结尾处「仍可能长成完整占位符」的最长后缀长度。
//
// 返回 0 表示结尾不可能是占位符前缀，调用方可以放心输出。流式还原靠它决定是否
// 需要等待后续文本：只可能暂缓最多 40 字节。
func viablePrefixLen(s string) int {
	max := placeholderLen - 1
	if len(s) < max {
		max = len(s)
	}
	for n := max; n >= 1; n-- {
		if isPlaceholderPrefix(s[len(s)-n:]) {
			return n
		}
	}
	return 0
}

// 链接可能跨多个增量事件，只保存当前单词的短尾与链接标记，不缓存整个回复。
type linkState struct {
	tail string
	link bool
}

func (l *linkState) feed(text string) {
	if i := strings.LastIndexAny(text, " \t\r\n"); i >= 0 {
		*l = linkState{}
		text = text[i+1:]
	}
	if l.link {
		return
	}
	word := l.tail + strings.ToLower(text)
	for _, prefix := range []string{"//", "](", "www.", "mailto:", "data:", "href=", "src=", "?", "&"} {
		if strings.Contains(word, prefix) {
			l.link = true
			return
		}
	}
	l.tail = strings.Clone(word[max(0, len(word)-7):])
}

// 限制回填放大：同一大段私钥被模型重复输出时，超过预算的部分保留占位符。
type restoreContext struct {
	mapping map[string]string
	added   int
}

func (c *restoreContext) segments(segs []string, link *linkState) ([]string, bool) {
	outs := make([]strings.Builder, len(segs))
	combined := strings.Join(segs, "")
	bounds := make([]int, len(segs))
	off := 0
	for i, s := range segs {
		bounds[i] = off
		off += len(s)
	}
	seg := 0
	// advance 返回 pos 所在的段下标；pos 单调递增，故只需向前推进。
	advance := func(pos int) int {
		for seg < len(segs)-1 && pos >= bounds[seg+1] {
			seg++
		}
		return seg
	}
	// emit 把 combined[from:to] 按段边界写入对应输出。
	emit := func(from, to int) {
		for from < to {
			idx := advance(from)
			end := len(combined)
			if idx+1 < len(segs) {
				end = bounds[idx+1]
			}
			if to < end {
				end = to
			}
			outs[idx].WriteString(combined[from:end])
			from = end
		}
	}
	changed := false
	for i := 0; i < len(combined); {
		j := strings.Index(combined[i:], placeholderPrefix)
		if j < 0 {
			link.feed(combined[i:])
			emit(i, len(combined))
			break
		}
		start := i + j
		end, ok := placeholderEnd(combined, start)
		if !ok {
			// 不是完整占位符：只前进一个字节，避免漏掉重叠的前缀。
			link.feed(combined[i : start+1])
			emit(i, start+1)
			i = start + 1
			continue
		}
		link.feed(combined[i:start])
		rep, known := c.mapping[combined[start:end]]
		if !known || link.link || c.added+len(rep) > 1<<20 {
			emit(i, end)
		} else {
			emit(i, start)
			outs[advance(start)].WriteString(rep)
			c.added += len(rep)
			changed = true
		}
		link.tail = ""
		i = end
	}
	res := make([]string, len(segs))
	for i := range outs {
		res[i] = outs[i].String()
	}
	return res, changed
}

// restoreText 还原单段完整文本。
func (c *restoreContext) restoreText(s string) (string, bool) {
	outs, changed := c.segments([]string{s}, &linkState{})
	return outs[0], changed
}

// JSON 还原完整 JSON 响应体里的占位符。
//
// 只改写白名单字段；解析失败或没有任何命中时原样返回入参（不重新序列化），
// 保证未命中的响应体逐字节不变。还原后的明文由 canonical 重新转义。
func JSON(body []byte, mapping map[string]string) []byte {
	if len(body) == 0 || len(mapping) == 0 {
		return body
	}
	root, err := canonical.Parse(body)
	if err != nil {
		// 解析失败：原样返回，绝不因为「尽力还原」而吐出额外明文。
		return body
	}
	changed := false
	ctx := restoreContext{mapping: mapping}
	for _, f := range collectFields(root) {
		if f.argument {
			changed = ctx.argument(f.value) || changed
			continue
		}
		if f.value == nil || !f.value.IsString() {
			continue
		}
		out, ok := ctx.restoreText(f.value.Str)
		if !ok {
			continue
		}
		f.value.Str = out
		changed = true
	}
	if !changed {
		return body
	}
	return []byte(canonical.DumpsOrdered(root))
}
