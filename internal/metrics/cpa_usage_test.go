package metrics

import (
	"testing"
	"time"
)

func TestCPAImageAccountingUpgrade(t *testing.T) {
	s := tempStore(t)
	ctx := t.Context()
	at := nowBeijing().Unix()
	if _, err := s.writeDB.Exec(`ALTER TABLE cpa_usage DROP COLUMN image_count;
		ALTER TABLE cpa_usage DROP COLUMN billing_details;
		ALTER TABLE cpa_usage DROP COLUMN image_request;
		INSERT INTO cpa_usage VALUES ('i','old','a',?,'gpt-image',1,0,27,0,0,0)`, at-4); err != nil {
		t.Fatal(err)
	}
	if err := s.initCPAUsage(); err != nil {
		t.Fatal(err)
	}
	zero, two, three := int64(0), int64(2), int64(3)
	input, output, cached := int64(5), int64(9), int64(1)
	var batch []CPAExecution
	for i, count := range []*int64{nil, &zero, &two, &three} {
		batch = append(batch, CPAExecution{Account: "a", Execution: string(rune('a' + i)), QuotaRequest: QuotaRequest{
			At: at - 3 + int64(i), Model: "gpt-image", Success: true, ImageRequest: true, ImageCount: count,
		}})
	}
	batch[2].Billing = BillingDetails{ImageInput: &input, ImageOutput: &output, ImageCached: &cached, ServiceTier: "priority"}
	if n, err := s.RecordCPAUsage(ctx, "i", append(batch, batch[2])); err != nil || n != 4 {
		t.Fatalf("重复执行不应重复计数: %d, %v", n, err)
	}
	if err := s.initCPAUsage(); err != nil {
		t.Fatal(err)
	}
	rows, err := s.CPAUsage(ctx, "a", at-5, at)
	if err != nil || len(rows) != 5 || rows[0].Prompt != 27 || rows[0].ImageRequest || rows[0].ImageCount != nil ||
		!rows[1].ImageRequest || rows[1].ImageCount != nil || rows[2].ImageCount == nil || *rows[2].ImageCount != 0 {
		t.Fatalf("旧记录、未知张数与明确零张应当可区分: %+v %v", rows, err)
	}
	if d := rows[3].Billing; rows[0].Billing != (BillingDetails{}) || d.ImageInput == nil || *d.ImageInput != 5 || d.ImageOutput == nil || *d.ImageOutput != 9 || d.ImageCached == nil || *d.ImageCached != 1 || d.Images == nil || *d.Images != 2 || d.ServiceTier != "priority" {
		t.Fatal("CPA 新增计价维度未保留或旧记录被污染")
	}
	totals, err := s.CPAUsageTotals(ctx, "i", at-5, at)
	groups := totals["a"]
	if err != nil || len(groups) != 4 || groups[0].ImageRequest || groups[0].Count != 1 || groups[0].ImageCount != nil ||
		!groups[1].ImageRequest || groups[1].Count != 2 || groups[1].ImageCount == nil || *groups[1].ImageCount != 3 ||
		groups[2].Billing.ServiceTier != "priority" || groups[2].Count != 1 || groups[2].ImageCount == nil || *groups[2].ImageCount != 2 ||
		!groups[3].ImageRequest || groups[3].Count != 1 || groups[3].ImageCount != nil {
		t.Fatalf("生图标识和已知、未知张数应独立聚合: %+v %v", groups, err)
	}
}

func TestCPAUsageBoundaries(t *testing.T) {
	s := tempStore(t)
	ctx := t.Context()
	now := time.Now().Truncate(time.Second)
	installClock(t, now)
	at := now.Unix()
	batch := []CPAExecution{
		{Account: "a", Execution: "r1", QuotaRequest: QuotaRequest{At: at, Model: "m", Prompt: 100, Success: true}},
		{Account: "a", Execution: "r2", QuotaRequest: QuotaRequest{At: at - 1, Model: "m", Prompt: 90, Success: true}},
		{Account: "a", Execution: "r3", QuotaRequest: QuotaRequest{At: at - 2, Model: "m", Incomplete: true}},
		{Account: "b", Execution: "r4", QuotaRequest: QuotaRequest{At: at, Model: "m", Success: true, Incomplete: true}},
	}
	if n, err := s.RecordCPAUsage(ctx, "i", batch); err != nil || n != 4 {
		t.Fatalf("写入: %d %v", n, err)
	}
	rows, err := s.CPAUsage(ctx, "a", at-2, at)
	if err != nil || len(rows) != 2 || rows[0].At != at-1 || rows[1].At != at {
		t.Fatalf("区间、顺序或隔离错误: %+v %v", rows, err)
	}
	totals, err := s.CPAUsageTotals(ctx, "i", at-3, at)
	if err != nil || len(totals["a"]) != 2 || totals["a"][1].Count != 2 || totals["a"][1].Prompt != 190 || len(totals["b"]) != 1 || !totals["b"][0].Incomplete {
		t.Fatalf("分组或缺失标识错误: %+v %v", totals, err)
	}
	installClock(t, now.Add(35*24*time.Hour))
	if _, err := s.RecordCPAUsage(ctx, "i", nil); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := s.readDB.QueryRow(`SELECT COUNT(*) FROM cpa_usage`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("未正确清理 35 天前数据: %d %v", n, err)
	}
}
