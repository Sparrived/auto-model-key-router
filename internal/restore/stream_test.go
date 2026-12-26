package restore

import (
	"errors"
	"io"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/Sparrived/auto-model-key-router/internal/canonical"
)

// deltaTexts 按到达顺序取出输出里各事件的 delta.text。
func deltaTexts(t *testing.T, out string) []string {
	t.Helper()
	var texts []string
	for _, block := range strings.Split(out, "\n\n") {
		for _, line := range strings.Split(block, "\n") {
			if !strings.HasPrefix(line, "data:") {
				continue
			}
			root, err := canonical.ParseString(strings.TrimSpace(strings.TrimPrefix(line, "data:")))
			if err != nil {
				continue
			}
			if txt := root.Lookup("delta").Lookup("text"); txt.IsString() {
				texts = append(texts, txt.Str)
			}
		}
	}
	return texts
}

// writeChunks 把 s 按 size 字节一块写入 w。
func writeChunks(t *testing.T, w *Writer, s string, size int) {
	t.Helper()
	for i := 0; i < len(s); i += size {
		end := i + size
		if end > len(s) {
			end = len(s)
		}
		if _, err := w.Write([]byte(s[i:end])); err != nil {
			t.Fatalf("写入失败：%v", err)
		}
	}
}

// TestStreamRestoresAcrossChunksAndEvents 覆盖任意分块与跨事件占位符。
func TestStreamRestoresAcrossChunksAndEvents(t *testing.T) {
	secret := "sk-live-A"
	mapping := map[string]string{ph(hexA): secret}
	sse := "event: content_block_delta\n" +
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"key={{AMKR_0123"}}` + "\n\n" +
		"event: content_block_delta\n" +
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"456789abcdef0123456789abcdef}}"}}` + "\n\n" +
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n" +
		"data: [DONE]\n\n"

	for _, size := range []int{1, 7, len(sse)} {
		rec := httptest.NewRecorder()
		w := Stream(rec, mapping)
		writeChunks(t, w, sse, size)
		if err := w.Close(); err != nil {
			t.Fatalf("Close 失败：%v", err)
		}
		out := rec.Body.String()
		if strings.Contains(out, placeholderPrefix) {
			t.Fatalf("分块 %d：仍有占位符未还原：%q", size, out)
		}
		if n := strings.Count(out, secret); n != 1 {
			t.Fatalf("分块 %d：明文出现 %d 次：%q", size, n, out)
		}
		// 完成事件与协议语义保持原样。
		if !strings.Contains(out, "event: message_stop") || !strings.Contains(out, "data: [DONE]") {
			t.Fatalf("分块 %d：完成事件丢失：%q", size, out)
		}
		// 跨事件占位符的明文整体落在起点所在事件，后一个事件文本为空。
		if got := deltaTexts(t, out); len(got) != 2 || got[0] != "key="+secret || got[1] != "" {
			t.Fatalf("分块 %d：增量文本不符合预期：%q", size, got)
		}
	}
}

// TestStreamKeepsSignatureThinkingAndToolDeltas 覆盖签名、思考、工具参数与错误事件不还原。
func TestStreamKeepsSignatureThinkingAndToolDeltas(t *testing.T) {
	secret := "sk-live-A"
	mapping := map[string]string{ph(hexA): secret}
	kept := []string{
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"` + ph(hexA) + `"}}`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"` + ph(hexA) + `"}}`,
		`data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"k\":\"` + ph(hexA) + `\"}"}}`,
		`data: {"type":"error","error":{"message":"` + ph(hexA) + `"}}`,
	}
	sse := strings.Join(kept, "\n\n") + "\n\n" +
		`data: {"type":"content_block_delta","index":2,"delta":{"type":"text_delta","text":"ok ` + ph(hexA) + `"}}` + "\n\n"

	rec := httptest.NewRecorder()
	w := Stream(rec, mapping)
	writeChunks(t, w, sse, 13)
	if err := w.Close(); err != nil {
		t.Fatalf("Close 失败：%v", err)
	}
	out := rec.Body.String()
	if n := strings.Count(out, placeholderPrefix); n != len(kept) {
		t.Fatalf("应保留 %d 处占位符，实际 %d：%q", len(kept), n, out)
	}
	if n := strings.Count(out, secret); n != 1 {
		t.Fatalf("明文出现 %d 次：%q", n, out)
	}
	for _, line := range kept {
		if !strings.Contains(out, line) {
			t.Fatalf("事件被改写：%s", line)
		}
	}
}

// TestStreamIsolatesTextChannels 覆盖独立文本通道：不同通道的半截占位符互不拼接，
// 且输出顺序仍按到达顺序。
func TestStreamIsolatesTextChannels(t *testing.T) {
	secretA, secretB := "sk-live-A", "sk-live-B"
	mapping := map[string]string{ph(hexA): secretA, ph(hexB): secretB}
	event := func(index int, text string) string {
		return `data: {"type":"content_block_delta","index":` + strconv.Itoa(index) +
			`,"delta":{"type":"text_delta","text":"` + text + `"}}` + "\n\n"
	}
	sse := event(0, "a{{AMKR_0123") +
		event(1, "b{{AMKR_fedc") +
		event(1, "ba9876543210fedcba9876543210}}") +
		event(0, "456789abcdef0123456789abcdef}}")

	rec := httptest.NewRecorder()
	w := Stream(rec, mapping)
	writeChunks(t, w, sse, 9)
	if err := w.Close(); err != nil {
		t.Fatalf("Close 失败：%v", err)
	}
	out := rec.Body.String()
	if strings.Contains(out, placeholderPrefix) {
		t.Fatalf("仍有占位符未还原：%q", out)
	}
	want := []string{"a" + secretA, "b" + secretB, "", ""}
	got := deltaTexts(t, out)
	if len(got) != len(want) {
		t.Fatalf("事件数量不符：%q", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("第 %d 个事件文本 = %q，期望 %q（全部：%q）", i, got[i], want[i], got)
		}
	}
}

// TestStreamPassesThroughNonRestorableEvents 覆盖注释、多 data 行、非 JSON 与 [DONE]。
func TestStreamPassesThroughNonRestorableEvents(t *testing.T) {
	mapping := map[string]string{ph(hexA): "sk-live-A"}
	sse := ": keep-alive\n\n" +
		"event: ping\n\n" +
		`data: {"type":"a","text":"` + ph(hexA) + `"}` + "\n" +
		`data: {"type":"b"}` + "\n\n" +
		"data: not-json\n\n" +
		"data: [DONE]\n\n"

	rec := httptest.NewRecorder()
	w := Stream(rec, mapping)
	writeChunks(t, w, sse, 5)
	if err := w.Close(); err != nil {
		t.Fatalf("Close 失败：%v", err)
	}
	if out := rec.Body.String(); out != sse {
		t.Fatalf("不可处理的事件应逐字节透传：\n%q\n%q", out, sse)
	}
}

// TestStreamCloseFlushesPending 覆盖收尾：半截占位符原样输出，且 Close 幂等。
func TestStreamCloseFlushesPending(t *testing.T) {
	mapping := map[string]string{ph(hexA): "sk-live-A"}
	sse := `data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"tail {{AMKR_0123"}}` + "\n\n"

	rec := httptest.NewRecorder()
	w := Stream(rec, mapping)
	writeChunks(t, w, sse, len(sse))
	if rec.Body.Len() != 0 {
		t.Fatalf("半截占位符应暂缓输出，实际已输出：%q", rec.Body.String())
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close 失败：%v", err)
	}
	out := rec.Body.String()
	if !strings.Contains(out, "tail {{AMKR_0123") {
		t.Fatalf("收尾应原样输出半截占位符：%q", out)
	}
	if strings.Contains(out, "sk-live-A") {
		t.Fatalf("收尾不应吐出明文：%q", out)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("重复 Close 应返回 nil：%v", err)
	}
	if _, err := w.Write([]byte("data: {}\n\n")); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("Close 后写入应报错，实际：%v", err)
	}
}

// TestStreamOversizedEventPassthrough 覆盖内存上界：超大事件原样透传。
func TestStreamOversizedEventPassthrough(t *testing.T) {
	mapping := map[string]string{ph(hexA): "sk-live-A"}
	head := `data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"` +
		strings.Repeat("x", maxEventBytes+1024)
	tail := ph(hexA) + `"}}` + "\n\n"
	sse := head + tail

	rec := httptest.NewRecorder()
	w := Stream(rec, mapping)
	// 先写入不含事件边界的超长前缀：应触发原样透传，不再缓冲等待。
	if _, err := w.Write([]byte(head)); err != nil {
		t.Fatalf("写入失败：%v", err)
	}
	if _, err := w.Write([]byte(tail)); err != nil {
		t.Fatalf("写入失败：%v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close 失败：%v", err)
	}
	out := rec.Body.String()
	if out != sse {
		t.Fatalf("超大事件应原样透传（长度 %d，实际 %d）", len(sse), len(out))
	}
	if strings.Contains(out, "sk-live-A") {
		t.Fatalf("超大事件不应还原出明文")
	}
}

// 敏感值只进入当前助手正文；即使是合法的占位符，也不能被嵌进链接或签名字段。
func TestStreamProtectsLinksErrorsAndSignedParts(t *testing.T) {
	tag := ph(hexA)
	const secret = "demo-original"
	chat := func(index, text string) string {
		return `data: {"choices":[{"index":` + index + `,"delta":{"content":` + strconv.Quote(text) + `}}]}` + "\n\n"
	}
	prefix := chat("0", "https:") + chat("0", "//example.org/") + chat("0", tag[:17]) + chat("0", tag[17:])
	prefix += "event: error\n" + chat("1", tag)
	prefix += `data: {"candidates":[{"content":{"parts":[{"text":"` + tag + `","thoughtSignature":"signed"}]}}]}` + "\n\n"
	prefix += chat("2", tag[:13]) + chat("3", tag[13:])
	rec := httptest.NewRecorder()
	w := Stream(rec, map[string]string{tag: secret})
	writeChunks(t, w, prefix+chat("1", tag), 3)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if got := rec.Body.String(); got != prefix+chat("1", secret) {
		t.Fatalf("跨通道、URL 或错误事件被错误还原：%s", got)
	}
}
