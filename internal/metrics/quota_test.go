package metrics

import (
	"context"
	"math"
	"slices"
	"testing"
	"time"
)

func TestQuotaHistoryUpgrade(t *testing.T) {
	s := tempStore(t)
	if _, err := s.writeDB.Exec(`ALTER TABLE quota_samples DROP COLUMN attributable`); err != nil {
		t.Fatal(err)
	}
	now := nowBeijing().Unix()
	if _, err := s.writeDB.Exec(`INSERT INTO quota_samples VALUES ('old', ?, .8, 0)`, now); err != nil {
		t.Fatal(err)
	}
	if err := s.initQuotaSamples(); err != nil {
		t.Fatal(err)
	}
	rows, err := s.QuotaHistory(t.Context(), "old", now)
	if err != nil || len(rows) != 1 || rows[0].Remaining != .8 || rows[0].Attributable {
		t.Fatalf("旧样本仅可用于速度预测: %v, %v", rows, err)
	}
}

func TestCurrentCapacityRejectsRefillAndFuture(t *testing.T) {
	s := tempStore(t)
	now := time.Now().Unix()
	p := QuotaSample{Key: "a", At: now - 1200, Reset: now + 3600, Remaining: .6, Attributable: true}
	if err := s.RecordQuotaCapacity(t.Context(), p, .1, 8000000); err != nil {
		t.Fatal(err)
	}
	q := p
	q.At = now - 60
	q.Remaining = .55
	q.Reset++
	if err := s.RecordQuotaSamples(t.Context(), []QuotaSample{p, q}); err != nil {
		t.Fatal(err)
	}
	if n, at := s.CurrentQuotaCapacity(t.Context(), q); n != 8000000 || at != p.At {
		t.Fatal("断采后同周期代表值丢失", n, at)
	}
	earlier := p
	earlier.At--
	if n, _ := s.CurrentQuotaCapacity(t.Context(), earlier); n != 0 {
		t.Fatal("不应读取未来数据")
	}
	q.At = now
	q.Remaining = .9
	if err := s.RecordQuotaSamples(t.Context(), []QuotaSample{q}); err != nil {
		t.Fatal(err)
	}
	if n, _ := s.CurrentQuotaCapacity(t.Context(), q); n != 0 {
		t.Fatal("同重置时刻的回升也要切段")
	}
}

func TestQuotaHistory(t *testing.T) {
	ctx := context.Background()
	const now = 1800000000
	installClock(t, time.Unix(now, 0))
	s := tempStore(t)
	a := QuotaSample{Key: "a", At: now - 60, Remaining: 0.75, Reset: now + 3600}
	b := QuotaSample{Key: "a", At: now, Remaining: 0.75, Reset: now + 3600}
	if err := s.RecordQuotaSamples(ctx, []QuotaSample{
		b, a, a, {Key: "other", At: now}, {Key: "a", At: now - 1, Remaining: math.NaN()},
	}); err != nil {
		t.Fatal(err)
	}
	got, err := s.QuotaHistory(ctx, "a", a.At)
	if err != nil || !slices.Equal(got, []QuotaSample{a, b}) {
		t.Fatalf("应按观测时间去重并保留不同时间的相同读数: %v, %v", got, err)
	}
	got, err = s.QuotaHistory(ctx, "a", a.At+1)
	if err != nil || !slices.Equal(got, []QuotaSample{b}) {
		t.Fatalf("起始时间过滤错误: %v, %v", got, err)
	}
}

func TestQuotaRetention(t *testing.T) {
	ctx := context.Background()
	const start = 1800000000
	installClock(t, time.Unix(start, 0))
	s := tempStore(t)
	p := QuotaSample{Key: "a", At: start, Remaining: 1}
	if err := s.RecordQuotaSamples(ctx, []QuotaSample{p, {Key: "a", At: start - 1}}); err != nil {
		t.Fatal(err)
	}
	installClock(t, time.Unix(start, 0).Add(7*24*time.Hour))
	got, err := s.QuotaHistory(ctx, "a", 0)
	if err != nil || !slices.Equal(got, []QuotaSample{p}) {
		t.Fatalf("没有新巡检时仍应仅返回最近七天: %v, %v", got, err)
	}
	if err := s.RecordQuotaSamples(ctx, []QuotaSample{{Key: "b", At: nowBeijing().Unix()}}); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := s.readDB.QueryRow(`SELECT count(*) FROM quota_samples WHERE window_key = 'a'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("其他窗口的巡检也应物理清理过期记录: %d, %v", count, err)
	}
}
