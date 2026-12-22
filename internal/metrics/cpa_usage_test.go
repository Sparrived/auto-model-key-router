package metrics

import (
	"testing"
	"time"
)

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
