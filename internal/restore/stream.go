package restore

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/Sparrived/auto-model-key-router/internal/canonical"
)

const (
	// maxEventBytes 是单个 SSE 事件的缓冲上限。超过后该事件原样透传，避免无界缓冲。
	maxEventBytes = 1 << 20
	// 整个流共用同一个字节上限。正文只等一个占位符的尾部，工具需等完整 JSON。
	maxQueueBytes     = 4 << 20
	maxTextEvents     = 128
	maxArgumentEvents = 4096
)

// Writer 是包在 http.ResponseWriter 外层的 SSE 还原器。
//
// 使用约束：
//
//   - 只写入已完成协议转换的 SSE 字节；本包只识别 data: 载荷里的 JSON；
//   - 调用方必须调用 Close 收尾，否则仍在等待跨事件拼接的事件与残余字节不会输出；
//   - 事件严格按到达顺序输出：队首事件为了等待占位符补全而暂缓时，其后事件一并排队；
//   - Close 之后不应再写入。
type Writer struct {
	w http.ResponseWriter
	restoreContext
	links map[string]*linkState
	// nil 表示该通道已截断，不能把后续残片误当成独立参数。
	arguments        map[string]*pendingArguments
	stopNewArguments bool

	buf         []byte
	queue       []*sseEvent
	queuedBytes int
	passthrough bool
	closed      bool
	err         error
}

var (
	_ http.ResponseWriter = (*Writer)(nil)
	_ http.Flusher        = (*Writer)(nil)
)

// sseEvent 是一个已解析的 SSE 事件。
type sseEvent struct {
	// raw 是原始字节块（含结尾空行）。
	raw []byte
	// dataStart 与 dataEnd 是 data 载荷在 raw 里的字节区间；-1 表示不可处理。
	dataStart int
	dataEnd   int
	// root 是解析后的 data JSON；nil 表示原样输出。
	root *canonical.Value
	// fields 是允许还原的文本字段。
	fields []*textField
	// dirty 标记文本被改写过，需要重新序列化 data 载荷。
	dirty bool
}

// Stream 返回包装 w 的 SSE 还原器。
//
// mapping 是占位符到原值的映射，仅本次请求使用；Close 之后即被丢弃。
func Stream(w http.ResponseWriter, mapping map[string]string) *Writer {
	return &Writer{w: w, restoreContext: restoreContext{mapping: mapping}, links: make(map[string]*linkState)}
}

// Header 透传给底层 ResponseWriter。
func (w *Writer) Header() http.Header { return w.w.Header() }

// WriteHeader 透传给底层 ResponseWriter。
func (w *Writer) WriteHeader(code int) { w.w.WriteHeader(code) }

// Flush 刷新底层 ResponseWriter。
func (w *Writer) Flush() { w.flushUnderlying() }

// Write 接收任意分块的 SSE 字节，按事件边界切分后还原。
func (w *Writer) Write(p []byte) (int, error) {
	if w.closed {
		return 0, io.ErrClosedPipe
	}
	if w.err != nil {
		return 0, w.err
	}
	if w.passthrough {
		return len(p), w.writeRaw(p)
	}
	w.buf = append(w.buf, p...)
	for {
		start, size, ok := eventBoundary(w.buf)
		if (!ok && len(w.buf) > maxEventBytes) || start+size > maxEventBytes {
			// 已无法推断后续片段是否在同一 URL 中；先按序排空，再对剩余流关闭还原。
			if err := w.drain(); err != nil {
				return 0, err
			}
			w.passthrough = true
			err := w.writeRaw(w.buf)
			w.buf = nil
			return len(p), err
		}
		if !ok {
			return len(p), nil
		}
		block := w.buf[:start+size]
		w.buf = w.buf[start+size:]
		if err := w.push(block); err != nil {
			return 0, err
		}
	}
}

// Close 收尾：按到达顺序输出仍在排队的事件与残余字节。
//
// 仍未能拼接的增量字段按单事件独立还原，结尾处的半截占位符保持原样。
func (w *Writer) Close() error {
	if w.closed {
		return nil
	}
	w.closed = true
	defer func() { w.mapping, w.links, w.buf, w.queue, w.arguments = nil, nil, nil, nil, nil }()
	if w.err != nil {
		return w.err
	}
	if err := w.drain(); err != nil {
		return err
	}
	return w.writeRaw(w.buf)
}

func (w *Writer) drain() error {
	for id := range w.arguments {
		w.abandonArgument(id)
	}
	for len(w.queue) > 0 {
		w.finalizeEvent(w.queue[0])
		if err := w.emit(w.queue[0]); err != nil {
			return err
		}
		w.pop()
	}
	return nil
}

// push 把一个完整事件块入队，并尝试输出队首。
func (w *Writer) push(block []byte) error {
	if len(w.mapping) == 0 {
		return w.writeRaw(block)
	}
	ev := parseEvent(block)
	if ev.root != nil {
		w.restoreComplete(ev)
	}
	w.queue = append(w.queue, ev)
	w.queuedBytes += len(block)
	for len(w.queue) > 0 && w.resolveHead() {
		if err := w.emit(w.queue[0]); err != nil {
			return err
		}
		w.pop()
	}
	if w.queuedBytes > maxQueueBytes || len(w.queue) > maxArgumentEvents {
		return w.drain()
	}
	return nil
}

// resolveHead 尝试补全队首事件的增量字段；返回 false 表示仍需等待后续事件。
func (w *Writer) resolveHead() bool {
	head := w.queue[0]
	for _, f := range head.fields {
		if !f.stream || f.resolved {
			continue
		}
		if f.argument {
			return false
		}
		if len(w.queue) > maxTextEvents {
			// 超长等待时只结束当前正文尾片，不能因此停用其它工具通道。
			w.setText(f, w.segments([]string{f.value.Str}, f.channel)[0])
			f.resolved = true
			continue
		}
		segs := []string{f.value.Str}
		targets := []*textField{f}
		needMore := viablePrefixLen(f.value.Str) > 0
		for _, ev := range w.queue[1:] {
			if !needMore {
				break
			}
			for _, g := range ev.fields {
				if !g.stream || g.resolved || g.channel != f.channel {
					continue
				}
				segs = append(segs, g.value.Str)
				targets = append(targets, g)
			}
			needMore = viablePrefixLen(strings.Join(segs, "")) > 0
		}
		if needMore {
			return false
		}
		outs := w.segments(segs, f.channel)
		for i, t := range targets {
			w.setText(t, outs[i])
			t.resolved = true
		}
	}
	return true
}

// 只在完整的 JSON 参数对象到达后才回填。一个增量可能落在转义序列、键名或
// 占位符内部；按调用位置分流，不能把并行工具的半截参数拼到一起。
type pendingArguments struct {
	data  strings.Builder
	parts []*textField
}

func (w *Writer) pushArgument(f *textField) {
	p, seen := w.arguments[f.channel]
	// JSON 前后的独立空白可以直接发送，字符串内部的空白则必须原样拼接。
	if len(f.channel) > 512 || f.value.Str == "" || (seen && p == nil) || (!seen && strings.TrimSpace(f.value.Str) == "") {
		f.resolved = true
		return
	}
	if !seen {
		// 限制同时等待及已截断的通道数。触顶后不再接收新通道，已有的仍可完成。
		if w.stopNewArguments || len(w.arguments) >= 256 {
			w.stopNewArguments = true
			f.resolved = true
			return
		}
		if w.arguments == nil {
			w.arguments = make(map[string]*pendingArguments)
		}
		p = &pendingArguments{}
		w.arguments[f.channel] = p
	}
	p.parts = append(p.parts, f)
	if p.data.Len()+len(f.value.Str) > maxEventBytes {
		w.abandonArgument(f.channel)
		return
	}
	p.data.WriteString(f.value.Str)
	last := strings.TrimRight(f.value.Str, " \r\n\t")
	if !strings.HasSuffix(last, "}") && !strings.HasSuffix(last, "]") {
		return
	}
	if !json.Valid([]byte(p.data.String())) {
		return
	}
	delete(w.arguments, f.channel)
	value := canonical.NewString(p.data.String())
	changed := w.argument(value)
	for _, part := range p.parts {
		part.resolved = true
		if changed {
			// 保留原事件及顺序；只在最后一个增量交付一次重编码后的完整参数。
			w.setText(part, "")
		}
	}
	if changed {
		w.setText(f, value.Str)
	}
}

// 仅降级截断的通道，其他并行调用和后续调用仍独立还原。
func (w *Writer) abandonArgument(id string) {
	if pending := w.arguments[id]; pending != nil {
		for _, part := range pending.parts {
			part.resolved = true
		}
		w.arguments[id] = nil
	}
}

// 完整字段当场还原；工具参数增量先收集，不占用正文的拼接状态。
func (w *Writer) restoreComplete(ev *sseEvent) {
	for _, f := range ev.fields {
		if f.argument {
			if f.stream {
				w.pushArgument(f)
			} else if w.argument(f.value) {
				ev.dirty = true
			}
			continue
		}
		if f.stream {
			continue
		}
		out, _ := w.restoreText(f.value.Str)
		w.setText(f, out)
	}
}

// finalizeEvent 在收尾或强制输出时，把仍未拼接的增量字段按单事件独立还原。
func (w *Writer) finalizeEvent(ev *sseEvent) {
	for _, f := range ev.fields {
		if f.resolved || !f.stream || f.argument {
			continue
		}
		w.setText(f, w.segments([]string{f.value.Str}, f.channel)[0])
		f.resolved = true
	}
}

// 每个输出通道单独保留链接状态，禁止不同候选项互相影响。
func (w *Writer) segments(segs []string, channel string) []string {
	l := w.links[channel]
	if l == nil {
		if len(w.links) >= 256 || len(channel) > 512 {
			return segs
		}
		l = new(linkState)
		w.links[channel] = l
	}
	outs, _ := w.restoreContext.segments(segs, l)
	return outs
}

func (w *Writer) setText(f *textField, out string) {
	if f.value.Str == out {
		return
	}
	f.value.Str = out
	if f.owner != nil {
		f.owner.dirty = true
	}
}

// pop 弹出队首事件。
func (w *Writer) pop() {
	ev := w.queue[0]
	w.queue[0] = nil
	w.queue = w.queue[1:]
	w.queuedBytes -= len(ev.raw)
}

// emit 输出一个事件；未改写的事件逐字节原样输出。
func (w *Writer) emit(ev *sseEvent) error {
	if _, err := w.w.Write(ev.bytes()); err != nil {
		w.err = err
		return err
	}
	w.flushUnderlying()
	return nil
}

// writeRaw 原样写出字节并刷新。
func (w *Writer) writeRaw(b []byte) error {
	if len(b) == 0 {
		return nil
	}
	if _, err := w.w.Write(b); err != nil {
		w.err = err
		return err
	}
	w.flushUnderlying()
	return nil
}

// flushUnderlying 刷新底层 ResponseWriter（若支持）。
func (w *Writer) flushUnderlying() {
	if f, ok := w.w.(http.Flusher); ok {
		f.Flush()
	}
}

// bytes 返回事件的输出字节：未改写时原样返回，改写后只替换 data 载荷。
func (ev *sseEvent) bytes() []byte {
	if !ev.dirty || ev.dataStart < 0 || ev.root == nil {
		return ev.raw
	}
	out := make([]byte, 0, len(ev.raw)+64)
	out = append(out, ev.raw[:ev.dataStart]...)
	out = append(out, canonical.DumpsOrdered(ev.root)...)
	out = append(out, ev.raw[ev.dataEnd:]...)
	return out
}

// eventBoundary 在 b 里找第一个 SSE 事件边界（空行），返回边界起点与长度。
func eventBoundary(b []byte) (int, int, bool) {
	best, size := -1, 0
	if i := bytes.Index(b, []byte("\n\n")); i >= 0 {
		best, size = i, 2
	}
	if i := bytes.Index(b, []byte("\r\n\r\n")); i >= 0 && (best < 0 || i < best) {
		best, size = i, 4
	}
	if best < 0 {
		return 0, 0, false
	}
	return best, size, true
}

// parseEvent 解析一个 SSE 事件块。
//
// 无 data 行、多 data 行、载荷非 JSON 或没有白名单字段时，事件原样输出。
func parseEvent(raw []byte) *sseEvent {
	ev := &sseEvent{raw: raw, dataStart: -1}
	dataLines := 0
	for pos := 0; pos < len(raw); {
		end, next := len(raw), len(raw)
		if i := bytes.IndexByte(raw[pos:], '\n'); i >= 0 {
			end = pos + i
			next = end + 1
		}
		lineEnd := end
		if lineEnd > pos && raw[lineEnd-1] == '\r' {
			lineEnd--
		}
		if name, ok := bytes.CutPrefix(raw[pos:lineEnd], []byte("event:")); ok {
			switch string(bytes.TrimSpace(name)) {
			case "error", "response.failed", "response.incomplete":
				return &sseEvent{raw: raw, dataStart: -1}
			}
		}
		if bytes.HasPrefix(raw[pos:lineEnd], []byte("data:")) {
			dataLines++
			if dataLines > 1 {
				// 多 data 行的事件不做还原，避免破坏事件语义。
				return &sseEvent{raw: raw, dataStart: -1}
			}
			start := pos + len("data:")
			if start < lineEnd && raw[start] == ' ' {
				start++
			}
			ev.dataStart = start
			ev.dataEnd = lineEnd
		}
		pos = next
	}
	if dataLines != 1 || ev.dataStart < 0 {
		return ev
	}
	payload := raw[ev.dataStart:ev.dataEnd]
	if len(bytes.TrimSpace(payload)) == 0 {
		ev.dataStart = -1
		return ev
	}
	root, err := canonical.Parse(payload)
	if err != nil {
		ev.dataStart = -1
		return ev
	}
	fields := collectFields(root)
	if len(fields) == 0 {
		ev.dataStart = -1
		return ev
	}
	ev.root = root
	ev.fields = fields
	for _, f := range fields {
		f.owner = ev
	}
	return ev
}
