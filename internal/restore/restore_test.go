package restore

import (
	"strconv"
	"strings"
	"testing"

	"github.com/Sparrived/auto-model-key-router/internal/canonical"
)

// ph 拼出合法占位符：{{AMKR_ + 32 位小写十六进制 + }}。
func ph(hex string) string { return placeholderPrefix + hex + "}}" }

const (
	hexA = "0123456789abcdef0123456789abcdef"
	hexB = "fedcba9876543210fedcba9876543210"
)

// lookupPath 按 "a/0/b" 形式取 JSON 节点，数字段当作数组下标。
func lookupPath(root *canonical.Value, path string) *canonical.Value {
	cur := root
	for _, seg := range strings.Split(path, "/") {
		if cur == nil {
			return nil
		}
		if i, err := strconv.Atoi(seg); err == nil {
			cur = cur.Index(i)
			continue
		}
		cur = cur.Lookup(seg)
	}
	return cur
}

// TestJSONRestoresOnlyVisibleText 覆盖四种协议：只有普通模型可见文本被还原，
// 工具参数、思考、签名与元数据保持占位符。
func TestJSONRestoresOnlyVisibleText(t *testing.T) {
	secretA, secretB := "sk-live-A", "sk-live-B"
	mapping := map[string]string{ph(hexA): secretA, ph(hexB): secretB}
	cases := []struct {
		name     string
		body     string
		restored []string
		kept     []string
	}{
		{
			name: "chat",
			body: `{"choices":[{"message":{"role":"assistant","content":"key=` + ph(hexA) + `",` +
				`"reasoning_content":"` + ph(hexA) + `",` +
				`"tool_calls":[{"id":"c1","type":"function","function":{"name":"f","arguments":"{\"k\":\"` + ph(hexB) + `\"}"}}]}}]}`,
			restored: []string{"choices/0/message/content"},
			kept:     []string{"choices/0/message/reasoning_content", "choices/0/message/tool_calls/0/function/arguments"},
		},
		{
			name: "anthropic",
			body: `{"type":"message","content":[` +
				`{"type":"text","text":"key=` + ph(hexA) + `"},` +
				`{"type":"thinking","thinking":"` + ph(hexA) + `","signature":"` + ph(hexB) + `"},` +
				`{"type":"tool_use","id":"t1","name":"f","input":{"key":"` + ph(hexB) + `"}}]}`,
			restored: []string{"content/0/text"},
			kept:     []string{"content/1/thinking", "content/1/signature", "content/2/input/key"},
		},
		{
			name: "responses",
			body: `{"object":"response","output":[` +
				`{"type":"message","content":[{"type":"output_text","text":"key=` + ph(hexA) + `"}]},` +
				`{"type":"function_call","name":"f","arguments":"{\"k\":\"` + ph(hexB) + `\"}"},` +
				`{"type":"reasoning","summary":[{"type":"summary_text","text":"` + ph(hexA) + `"}]}]}`,
			restored: []string{"output/0/content/0/text"},
			kept:     []string{"output/1/arguments", "output/2/summary/0/text"},
		},
		{
			name: "gemini",
			body: `{"candidates":[{"content":{"parts":[` +
				`{"text":"key=` + ph(hexA) + `"},` +
				`{"text":"` + ph(hexB) + `","thought":true},` +
				`{"functionCall":{"name":"f","args":{"key":"` + ph(hexB) + `"}}}]}}]}`,
			restored: []string{"candidates/0/content/parts/0/text"},
			kept:     []string{"candidates/0/content/parts/1/text", "candidates/0/content/parts/2/functionCall/args/key"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := JSON([]byte(tc.body), mapping)
			root, err := canonical.Parse(out)
			if err != nil {
				t.Fatalf("输出不是合法 JSON：%v（%s）", err, out)
			}
			for _, path := range tc.restored {
				got := lookupPath(root, path)
				if got == nil || !got.IsString() {
					t.Fatalf("路径 %s 不是字符串", path)
				}
				if strings.Contains(got.Str, placeholderPrefix) || !strings.Contains(got.Str, secretA) {
					t.Fatalf("路径 %s 未还原：%q", path, got.Str)
				}
			}
			for _, path := range tc.kept {
				got := lookupPath(root, path)
				if got == nil || !got.IsString() {
					t.Fatalf("路径 %s 不是字符串", path)
				}
				if strings.Contains(got.Str, secretA) || strings.Contains(got.Str, secretB) {
					t.Fatalf("路径 %s 泄露了明文：%q", path, got.Str)
				}
				if !strings.Contains(got.Str, placeholderPrefix) {
					t.Fatalf("路径 %s 的占位符被改动：%q", path, got.Str)
				}
			}
		})
	}
}

// TestJSONKeepsUnknownPlaceholderAndEscapes 覆盖未知占位符、JSON 转义与失败退回。
func TestJSONKeepsUnknownPlaceholderAndEscapes(t *testing.T) {
	known := ph(hexA)
	unknown := ph(hexB)
	mapping := map[string]string{known: "pa\"ss\nword"}

	// 未知占位符保持原样；已知占位符还原后由 canonical 重新转义。
	body := []byte(`{"choices":[{"message":{"content":"a=` + known + ` b=` + unknown + `"}}]}`)
	root, err := canonical.Parse(JSON(body, mapping))
	if err != nil {
		t.Fatalf("输出不是合法 JSON：%v", err)
	}
	got := root.Lookup("choices").Index(0).Lookup("message").Lookup("content").Str
	if got != "a=pa\"ss\nword b="+unknown {
		t.Fatalf("还原结果不符合预期：%q", got)
	}

	// 转义写法（\\u007b）同样能还原。
	escaped := []byte(`{"choices":[{"message":{"content":"\u007b\u007bAMKR_` + hexA + `\u007d\u007d"}}]}`)
	root, err = canonical.Parse(JSON(escaped, mapping))
	if err != nil {
		t.Fatalf("转义载荷输出不是合法 JSON：%v", err)
	}
	if s := root.Lookup("choices").Index(0).Lookup("message").Lookup("content").Str; s != "pa\"ss\nword" {
		t.Fatalf("转义占位符未还原：%q", s)
	}

	// 解析失败与空映射都逐字节原样返回，不吐出任何明文。
	broken := []byte(`{"choices":`)
	if out := JSON(broken, mapping); string(out) != string(broken) {
		t.Fatalf("解析失败时应原样返回：%q", out)
	}
	if out := JSON(body, nil); string(out) != string(body) {
		t.Fatalf("空映射时应原样返回：%q", out)
	}
}

func TestJSONLeavesNonAssistantTextAndLinksMasked(t *testing.T) {
	tag := ph(hexA)
	for _, body := range []string{
		`{"content":[{"type":"text","text":"![x](https://example.org/path/` + tag + `)"}]}`,
		`{"error":{"message":"bad"},"output_text":"` + tag + `"}`,
		`{"choices":[{"message":{"role":"user","content":"` + tag + `"}}]}`,
		`{"content":[{"type":"text","text":"` + tag + `","signature":"sig"}]}`,
	} {
		if got := JSON([]byte(body), map[string]string{tag: "original"}); string(got) != body {
			t.Errorf("受保护响应发生变化：%s", got)
		}
	}
}
