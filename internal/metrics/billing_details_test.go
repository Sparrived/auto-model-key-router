package metrics

import (
	"path/filepath"
	"testing"

	"github.com/Sparrived/auto-model-key-router/internal/canonical"
)

func TestRequestBillingUpgradeAndRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "billing.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	status := int64(200)
	p := RecordParams{ModelID: "alias", KeyName: "key", StatusCode: &status, QuotaCredential: "cred"}
	if _, err = s.writeDB.Exec(`DROP TRIGGER delete_request_billing;DROP TABLE request_billing`); err != nil {
		t.Fatal(err)
	}
	if err = s.Record(p); err != nil {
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
	p.Usage, err = canonical.ParseString(`{"input_tokens":220,"output_tokens":50,
		"input_tokens_details":{"image_tokens":120,"cached_tokens":90,"cached_tokens_details":{"image_tokens":70}},
		"output_tokens_details":{"image_tokens":30},
		"billing_details":{"service_tier":"priority","images":2,"input_images":1,"resolution":"1024x1024","secret":"ignore"}}`)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Record(p); err != nil {
		t.Fatal(err)
	}
	items := historyItems(t, s, RequestHistoryParams{})
	if len(items) != 2 || items[1].Obj.Has("billing_details") {
		t.Fatal("旧记录不能回填计价分类")
	}
	b := items[0].Lookup("billing_details")
	if !b.IsObject() || b.Obj.Has("secret") || b.Lookup("image_cached_tokens").PyStr() != "70" || b.Lookup("service_tier").PyStr() != "priority" {
		t.Fatalf("请求明细缺少计价分类或不应透传的字段未过滤：%s", canonical.DumpsOrdered(b))
	}
	rows, err := s.QuotaUsage(t.Context(), "", "cred", 0, nowBeijing().Unix()+10)
	if err != nil || len(rows) != 2 || rows[0].Billing != (BillingDetails{}) {
		t.Fatalf("归属读取: %v, %v", rows, err)
	}
	d := rows[1].Billing
	if rows[1].Prompt != 220 || rows[1].Completion != 50 || rows[1].CacheRead != 90 || d.ImageInput == nil || *d.ImageInput != 120 || d.ImageOutput == nil || *d.ImageOutput != 30 || d.ImageCached == nil || *d.ImageCached != 70 || d.Images == nil || *d.Images != 2 || d.InputImages == nil || *d.InputImages != 1 || d.Resolution != "1024x1024" {
		t.Fatalf("不能把模态计数再加到总量：%+v", rows[1])
	}
	if _, err = s.writeDB.Exec(`DELETE FROM request_metrics`); err != nil {
		t.Fatal(err)
	}
	var left int
	if err = s.readDB.QueryRow(`SELECT COUNT(*) FROM request_billing`).Scan(&left); err != nil || left != 0 {
		t.Fatal("删除请求应同步清理计价信息", err)
	}
}

func TestBillingOnlyUsesExplicitBreakdowns(t *testing.T) {
	u, err := canonical.ParseString(`{"completion_tokens":400,"prompt_tokens_details":{"image_tokens":10,"cached_image_tokens":0},"billing_details":{"resolution":"720P","video_seconds":4.5,"service_tier":"private-value","images":-1}}`)
	if err != nil {
		t.Fatal(err)
	}
	b := billingFromUsage(u).Clean()
	if b.ImageInput == nil || *b.ImageInput != 10 || b.ImageCached == nil || *b.ImageCached != 0 || b.Images != nil || b.ImageOutput != nil || b.VideoSeconds == nil || *b.VideoSeconds != 4.5 || b.Resolution != "720p" || b.ServiceTier != "" {
		t.Fatalf("图片输入、文本补全与图片张数不能互推：%+v", b)
	}
}
