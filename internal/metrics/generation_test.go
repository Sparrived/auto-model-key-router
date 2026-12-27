package metrics

import (
	"path/filepath"
	"testing"

	"github.com/Sparrived/auto-model-key-router/internal/canonical"
	"github.com/Sparrived/auto-model-key-router/internal/generation"
)

func TestGenerationUpgradeAndIsolation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "metrics.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	recordShape(t, s, true, "responses", "high")
	if _, err = s.writeDB.Exec(`DROP TRIGGER delete_request_generation; DROP TABLE request_generation`); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if historyItem(t, s).Obj.Has("generation") {
		t.Fatal("升级前的请求不能用首包时间伪造正文观测")
	}
	status := int64(200)
	w := generation.Window{FirstMS: 3000, LastMS: 8000, Events: 79}
	p := RecordParams{ModelID: "m", KeyName: "k", StatusCode: &status, Stream: true, APIFormat: "responses", DurationMS: 8200, FirstTokenMS: 80,
		Generation:       generation.Sample{Text: w, Output: w, FirstBytes: 16, OutputBytes: 400},
		WorkerTierReport: "fast;auto;priority;default", QuotaCredential: "credential",
		Usage: mustCanonicalMetrics(t, `{"input_tokens":20,"output_tokens":1024,"output_tokens_details":{"reasoning_tokens":624},"service_tier":"default"}`)}
	if err := s.Record(p); err != nil {
		t.Fatal(err)
	}
	row := historyItems(t, s, RequestHistoryParams{})[0]
	g := row.Lookup("generation")
	if g.Lookup("estimated_first_tokens").PyStr() != "16" || g.Lookup("non_reasoning_tokens").PyStr() != "400" || g.Lookup("first_text_ms").PyStr() != "3000" || g.Lookup("last_text_ms").PyStr() != "8000" {
		t.Fatalf("生成观测不完整: %s", canonical.Dumps(g))
	}
	quota, err := s.QuotaUsage(t.Context(), "", "credential", 0, nowBeijing().Unix()+1)
	if err != nil || len(quota) != 1 || quota[0].Completion != 1024 || quota[0].Billing.ServiceTier != "default" || row.Lookup("billing_details").Lookup("codex_tier").Lookup("effective_service_tier").StringValue() != "priority" {
		t.Fatalf("测速不得改变用量、计价档位与实发档位: %+v %v", quota, err)
	}
	if _, err := s.writeDB.Exec(`DELETE FROM request_metrics`); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := s.readDB.QueryRow(`SELECT COUNT(*) FROM request_generation`).Scan(&n); err != nil || n != 0 {
		t.Fatal("清理请求时应同时清除测速信息", err)
	}
}

func TestGenerationToolWindowUpgrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "metrics.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	recordShape(t, s, true, "responses", "high")
	// 模拟 8.4.2 记录：有正文计时和工具标记，但不知道参数何时到达。
	if _, err := s.writeDB.Exec(`
		ALTER TABLE request_generation DROP COLUMN first_output_ms;
		ALTER TABLE request_generation DROP COLUMN last_output_ms;
		ALTER TABLE request_generation DROP COLUMN output_events;
		UPDATE request_generation SET first_text_ms=10,last_text_ms=800,text_events=2,has_tool_calls=1`); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	old := historyItem(t, s).Lookup("generation")
	if !old.Lookup("has_tool_calls").Truthy() || old.Lookup("last_text_ms").PyStr() != "800" || old.Obj.Has("output_events") {
		t.Fatalf("不能从旧正文回填工具窗口: %s", canonical.Dumps(old))
	}

	var sample generation.Sample
	sample.Observe(100, "", mustCanonicalMetrics(t, `{"choices":[{"delta":{"content":"先"}}]}`))
	sample.Observe(100, "", mustCanonicalMetrics(t, `{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{"}},{"index":1,"function":{"arguments":"{"}}]}}]}`))
	sample.Observe(1100, "", mustCanonicalMetrics(t, `{"choices":[{"delta":{"tool_calls":[{"index":1,"function":{"arguments":"\"b\":2}"}},{"index":0,"function":{"arguments":"\"a\":1}"}}]}}]}`))
	status := int64(200)
	if err := s.Record(RecordParams{ModelID: "m", KeyName: "k", StatusCode: &status, Stream: true, APIFormat: "chat/completions", DurationMS: 4000,
		Generation: sample, Usage: mustCanonicalMetrics(t, `{"completion_tokens":190,"completion_tokens_details":{"reasoning_tokens":20}}`)}); err != nil {
		t.Fatal(err)
	}
	g := historyItems(t, s, RequestHistoryParams{Limit: 1})[0].Lookup("generation")
	// 同批正文和两个左括号共 5 字节，随后两个片段共 12 字节。首批应扣 170 × 5 / 17 = 50。
	if g.Lookup("first_output_ms").PyStr() != "100" || g.Lookup("last_output_ms").PyStr() != "1100" || g.Lookup("output_events").PyStr() != "5" ||
		g.Lookup("last_text_ms").PyStr() != "100" || g.Lookup("text_events").PyStr() != "1" || g.Lookup("estimated_first_tokens").PyStr() != "50" {
		t.Fatalf("并行调用应共用输出窗口并按首批字节扣减: %s", canonical.Dumps(g))
	}
}

func TestGenerationParallelToolSnapshots(t *testing.T) {
	s := tempStore(t)
	status := int64(200)
	// 同一份结束快照：仅在两个工具都返回过增量时，才能用合计用量估速。
	final := mustCanonicalMetrics(t, `{"response":{"output":[{"type":"message"},{"type":"function_call","arguments":"{}"},{"type":"custom_tool_call","input":"code"}]}}`)
	for n := 0; n <= 2; n++ {
		var sample generation.Sample
		sample.Observe(100, "response.output_text.delta", mustCanonicalMetrics(t, `{"delta":"first"}`))
		sample.Observe(900, "response.output_text.delta", mustCanonicalMetrics(t, `{"delta":"last"}`))
		if n >= 1 {
			sample.Observe(1000, "response.function_call_arguments.delta", mustCanonicalMetrics(t, `{"output_index":1,"delta":"{}"}`))
		}
		if n == 2 {
			sample.Observe(1200, "response.custom_tool_call_input.delta", mustCanonicalMetrics(t, `{"output_index":2,"delta":"code"}`))
		}
		sample.Observe(1500, "response.completed", final)
		if err := s.Record(RecordParams{ModelID: "m", KeyName: "k", StatusCode: &status, Stream: true, APIFormat: "responses", DurationMS: 1800,
			Generation: sample, Usage: mustCanonicalMetrics(t, `{"output_tokens":120,"output_tokens_details":{"reasoning_tokens":0}}`)}); err != nil {
			t.Fatal(err)
		}
		g := historyItems(t, s, RequestHistoryParams{Limit: 1})[0].Lookup("generation")
		if !g.Lookup("has_tool_calls").Truthy() || g.Lookup("text_events").PyStr() != "2" {
			t.Fatalf("正文和工具标记不应互相影响: %s", canonical.Dumps(g))
		}
		if n < 2 {
			if g.Obj.Has("output_events") || !g.Lookup("estimated_first_tokens").IsNull() {
				t.Fatalf("只采到 %d 路工具增量，不能用局部窗口估速: %s", n, canonical.Dumps(g))
			}
		} else if g.Lookup("output_events").PyStr() != "4" || g.Lookup("last_output_ms").PyStr() != "1200" || g.Lookup("estimated_first_tokens").IsNull() {
			t.Fatalf("已采齐增量，结束快照不能重复计时或使样本失效: %s", canonical.Dumps(g))
		}
	}
}

func TestGenerationReasoningEvidence(t *testing.T) {
	s := tempStore(t)
	status := int64(200)
	w := generation.Window{FirstMS: 0, LastMS: 500, Events: 2}
	for _, tc := range []struct {
		usage, want string
		mixed       bool
	}{
		{`{"output_tokens":80,"output_tokens_details":{"thinking_tokens":32}}`, "32", false},
		{`{"completion_tokens":80,"completion_tokens_details":{"reasoning_tokens":0,"audio_tokens":0}}`, "0", false},
		{`{"completion_tokens":80}`, "null", false},
		{`{"completion_tokens":80,"completion_tokens_details":{"reasoning_tokens":81}}`, "null", false},
		{`{"completion_tokens":80,"reasoning_tokens":0,"completion_tokens_details":{"reasoning_tokens":60}}`, "null", false},
		{`{"completion_tokens":80,"completion_tokens_details":{"reasoning_tokens":0,"audio_tokens":50}}`, "0", true},
	} {
		if err := s.Record(RecordParams{ModelID: "m", KeyName: "k", StatusCode: &status, APIFormat: "messages", Stream: true,
			Usage: mustCanonicalMetrics(t, tc.usage), Generation: generation.Sample{Text: w, Output: w, FirstBytes: 2, OutputBytes: 80}, DurationMS: 700}); err != nil {
			t.Fatal(err)
		}
		g := historyItems(t, s, RequestHistoryParams{Limit: 1})[0].Lookup("generation")
		if canonical.Dumps(g.Lookup("reasoning_tokens")) != tc.want || g.Lookup("first_text_ms").IsNull() || g.Lookup("other_output").Truthy() != tc.mixed || g.Lookup("estimated_first_tokens").IsNull() != (tc.want == "null" || tc.mixed) {
			t.Fatalf("%s 不能混用未知和零推理: %s", tc.usage, canonical.Dumps(g))
		}
	}
}
