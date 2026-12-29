package restore

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/Sparrived/auto-model-key-router/internal/canonical"
)

// 确认两层 JSON 解码后的值而非匹配响应子串，避免参数被引号、反斜杠或换行截断。
func TestFullRestoreToolValues(t *testing.T) {
	tag := ph(hexA)
	secret := "a\"b\\c\n新行"
	mapping := map[string]string{tag: secret}
	args := `{"nested":["` + tag + `",12],"` + tag + `":"keep"}`
	for _, tc := range []struct {
		body, path string
	}{
		{`{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"TAG","function":{"name":"TAG","arguments":ARGS}}]}}]}`, "choices/0/message/tool_calls/0/function/arguments"},
		{`{"choices":[{"message":{"function_call":{"name":"TAG","arguments":ARGS}}}]}`, "choices/0/message/function_call/arguments"},
		{`{"output":[{"type":"function_call","call_id":"TAG","name":"f","arguments":ARGS}]}`, "output/0/arguments"},
		{`{"content":[{"type":"tool_use","id":"TAG","name":"f","input":OBJ}]}`, "content/0/input"},
		{`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"TAG","args":OBJ}}]}}]}`, "candidates/0/content/parts/0/functionCall/args"},
	} {
		body := strings.NewReplacer("TAG", tag, "ARGS", strconv.Quote(args), "OBJ", args).Replace(tc.body)
		out := JSON([]byte(body), mapping)
		root, err := canonical.Parse(out)
		if err != nil || !json.Valid(out) || strings.Count(string(out), tag) != strings.Count(body, tag)-1 {
			t.Fatalf("%s 错误替换了非参数字段：%s", tc.path, out)
		}
		v := lookupPath(root, tc.path)
		if v.IsString() {
			v, err = canonical.ParseString(v.Str)
		}
		if err != nil || v.Lookup("nested").Index(0).StringValue() != secret || v.Lookup(tag).StringValue() != "keep" {
			t.Fatalf("%s 未正确还原嵌套参数", tc.path)
		}
	}
	for _, body := range []string{
		`{"error":{"message":"bad"},"content":[{"type":"tool_use","input":{"v":"TAG"}}]}`,
		`{"choices":[{"message":{"role":"tool","tool_calls":[{"function":{"arguments":ARGS}}]}}]}`,
		`{"output":[{"type":"function_call","arguments":"bad-TAG"}]}`,
		`{"output":[{"type":"function_call_output","output":"TAG"}]}`,
		`{"content":[{"type":"tool_use","input":{"url":"https://example.invalid/?q=TAG"}}]}`,
		`{"output":[{"type":"function_call","arguments":"{\"url\":\"https://example.invalid/TAG\"}"}]}`,
		`{"content":[{"type":"tool_use","signature":"signed","input":{"v":"TAG"}}]}`,
		`{"candidates":[{"content":{"parts":[{"thoughtSignature":"s","functionCall":{"args":OBJ}}]}}]}`,
	} {
		body = strings.NewReplacer("TAG", tag, "ARGS", strconv.Quote(args), "OBJ", args).Replace(body)
		if got := JSON([]byte(body), mapping); string(got) != body {
			t.Errorf("错误、签名或非法参数不应改写：%s", got)
		}
	}
}

func TestStreamToolSnapshotsAndFailureBoundaries(t *testing.T) {
	tag := ph(hexA)
	mapping := map[string]string{tag: "fixture-result"}
	args := strconv.Quote(`{"id":"` + tag + `"}`)
	item := `{"type":"function_call","name":"test","arguments":` + args + `}`
	event := func(s string) string { return "data: " + s + "\n\n" }
	valid := event(`{"type":"response.function_call_arguments.done","arguments":`+args+`}`) +
		event(`{"type":"response.output_item.done","item":`+item+`}`) +
		event(`{"type":"response.completed","response":{"output":[`+item+`]}}`) +
		event(`{"candidates":[{"content":{"parts":[{"functionCall":{"args":{"id":"`+tag+`"}}}]}}]}`)
	invalid := "event: error\n" + event(`{"type":"response.output_item.done","item":`+item+`}`) +
		event(`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":`+strconv.Quote(`{"x":"`+tag)+`}}`) +
		event(`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"\"}"}}`) +
		"data: [DONE]\n\n"
	rec := httptest.NewRecorder()
	w := Stream(rec, mapping)
	writeChunks(t, w, valid+invalid, 7)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if got := rec.Body.String(); !strings.HasSuffix(got, invalid) || strings.Count(got, "fixture-result") != 4 {
		t.Fatalf("完整快照未还原，或错误与不同通道残片发生了改写：%s", got)
	}
}

func TestOversizeToolDoesNotDisableNextCall(t *testing.T) {
	tag := ph(hexA)
	rec := httptest.NewRecorder()
	w := Stream(rec, map[string]string{tag: "fixture-recovered"})
	frame := func(id, part string) string {
		return `data: {"type":"response.function_call_arguments.delta","item_id":"` + id + `","delta":` + strconv.Quote(part) + `}` + "\n\n"
	}
	part := strings.Repeat("x", maxEventBytes/2+1)
	bad := frame("a", `{"v":"`+part) + frame("a", part) + frame("a", tag+`"}`) + frame("a", `{"v":"`+tag+`"}`)
	good := frame("b", `{"v":"`+tag+`"}`)
	tail := frame("b", "  ") + "data: [DONE]\n\n"
	writeChunks(t, w, bad+good+tail, len(bad)+len(good)+len(tail))
	if out := rec.Body.String(); !strings.HasPrefix(out, bad) || strings.Count(out, "fixture-recovered") != 1 || !strings.HasSuffix(out, tail) {
		t.Fatal("超长参数只能降级本通道，独立空白不能卡住后续事件")
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestFullRestoreLongCommand(t *testing.T) {
	// 长命令可能被拆成数百次增量，不能用正文占位符的短尾等待上限截断整次工具调用。
	tag := ph(hexA)
	rec := httptest.NewRecorder()
	w := Stream(rec, map[string]string{tag: "restored-value"})
	fragment := func(text string) string {
		return `data: {"type":"response.function_call_arguments.delta","item_id":"cmd","delta":` + strconv.Quote(text) + `}` + "\n\n"
	}
	sse := fragment(`{"text":"`) + strings.Repeat(fragment("echo "), 240) + fragment(tag[:19]) + fragment(tag[19:]+`"}`)
	writeChunks(t, w, sse, 137)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if got := rec.Body.String(); !strings.Contains(got, "restored-value") || strings.Contains(got, placeholderPrefix) || strings.Count(got, "echo ") != 240 {
		t.Fatal("多次分片的命令应完整合并且仅还原参数值")
	}
}

func TestFullRestoreToolStream(t *testing.T) {
	first, second := ph(hexA), ph(hexB)
	mapping := map[string]string{first: "value\"1\n", second: "two\\2"}
	for _, tc := range []struct{ protocol, delta, path string }{
		{"chat", `{"choices":[{"index":0,"delta":{"tool_calls":[{"index":%d,"function":{"arguments":%s}}]}}]}`, "choices/0/delta/tool_calls/0/function/arguments"},
		{"messages", `{"type":"content_block_delta","index":%d,"delta":{"type":"input_json_delta","partial_json":%s}}`, "delta/partial_json"},
		{"responses", `{"type":"response.function_call_arguments.delta","item_id":"i%d","delta":%s}`, "delta"},
	} {
		t.Run(tc.protocol, func(t *testing.T) {
			frame := func(i int, part string) string {
				return "data: " + fmt.Sprintf(tc.delta, i, strconv.Quote(part)) + "\n\n"
			}
			sse := frame(0, `{"v":"`+first[:19]) + frame(1, `{"v":"`+second[:17]) + frame(0, first[19:]+`"}`) + frame(1, second[17:]+`"}`) + "data: [DONE]\n\n"
			rec := httptest.NewRecorder()
			w := Stream(rec, mapping)
			writeChunks(t, w, sse, 1)
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
			frames := strings.Split(rec.Body.String(), "\n\n")
			if len(frames) != 6 || frames[4] != "data: [DONE]" {
				t.Fatalf("事件数量或结束标记错误：%v", frames)
			}
			var parts [2]string
			for i, frame := range frames[:4] {
				v, err := canonical.ParseString(strings.TrimPrefix(frame, "data: "))
				if err != nil {
					t.Fatal(err)
				}
				parts[i%2] += lookupPath(v, tc.path).StringValue()
			}
			for i, tag := range []string{first, second} {
				var args map[string]string
				if json.Unmarshal([]byte(parts[i]), &args) != nil || args["v"] != mapping[tag] {
					t.Fatalf("并行工具参数串用或转义错误：%s", parts[i])
				}
			}
		})
	}
}
