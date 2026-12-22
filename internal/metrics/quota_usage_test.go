package metrics

import (
	"slices"
	"testing"
	"time"

	"github.com/Sparrived/auto-model-key-router/internal/canonical"
)

func TestQuotaUsageAttribution(t *testing.T) {
	s := tempStore(t)
	start := time.Date(2026, 12, 22, 23, 59, 59, 999999000, BeijingTZ())
	status, model := int64(200), "upstream"
	write := func(offset int, endpoint, credential, usage string, failed bool) {
		t.Helper()
		installClock(t, start.Add(time.Duration(offset)*time.Second))
		p := RecordParams{ModelID: "alias", UpstreamModelID: &model, StatusCode: &status,
			QuotaEndpoint: endpoint, QuotaCredential: credential, Failed: failed}
		if usage != "" {
			v, err := canonical.ParseString(usage)
			if err != nil {
				t.Fatal(err)
			}
			p.Usage = v
		}
		if err := s.Record(p); err != nil {
			t.Fatal(err)
		}
	}
	write(0, "e", "a", "", false)
	write(2, "e", "a", `{"prompt_tokens":20,"completion_tokens":8,"cache_read_input_tokens":6,"cached_tokens":9,"cache_creation_input_tokens":3}`, false)
	write(1, "e", "b", `{"cached_tokens":5}`, true)
	write(2, "e", "a", "", false)
	write(1, "", "", "", false)
	write(3, "e", "a", "", false)
	at := start.Unix()
	want := []QuotaRequest{
		{At: at + 1, Model: model, CacheRead: 5},
		{At: at + 2, Model: model, Success: true, Prompt: 20, Completion: 8, CacheRead: 6, CacheWrite: 3},
		{At: at + 2, Model: model, Success: true},
	}
	got, err := s.QuotaUsage(t.Context(), "e", "", at, at+2)
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("端点用量：%+v, %v", got, err)
	}
	got, err = s.QuotaUsage(t.Context(), "", "a", at, at+2)
	if err != nil || !slices.Equal(got, want[1:]) {
		t.Fatalf("凭据用量：%+v, %v", got, err)
	}
	if _, err := s.QuotaUsage(t.Context(), "e", "a", at, at+2); err == nil {
		t.Fatal("不能同时按两种指纹查询")
	}
	if _, err := s.writeDB.Exec(`DELETE FROM request_metrics`); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := s.readDB.QueryRow(`SELECT COUNT(*) FROM request_quota`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("主表删除后残留 %d 行归属，%v", n, err)
	}
}
