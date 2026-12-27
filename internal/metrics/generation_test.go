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
	p := RecordParams{ModelID: "m", KeyName: "k", StatusCode: &status, Stream: true, APIFormat: "responses", DurationMS: 8200, FirstTokenMS: 80,
		Generation:       generation.Sample{FirstMS: 3000, LastMS: 8000, Events: 79, FirstBytes: 16, TextBytes: 400},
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

func TestGenerationReasoningEvidence(t *testing.T) {
	s := tempStore(t)
	status := int64(200)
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
			Usage: mustCanonicalMetrics(t, tc.usage), Generation: generation.Sample{FirstMS: 0, LastMS: 500, Events: 2, FirstBytes: 2, TextBytes: 80}, DurationMS: 700}); err != nil {
			t.Fatal(err)
		}
		g := historyItems(t, s, RequestHistoryParams{Limit: 1})[0].Lookup("generation")
		if canonical.Dumps(g.Lookup("reasoning_tokens")) != tc.want || g.Lookup("first_text_ms").IsNull() || g.Lookup("other_output").Truthy() != tc.mixed || g.Lookup("estimated_first_tokens").IsNull() != (tc.want == "null" || tc.mixed) {
			t.Fatalf("%s 不能混用未知和零推理: %s", tc.usage, canonical.Dumps(g))
		}
	}
}
