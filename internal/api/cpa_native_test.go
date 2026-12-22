package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/Sparrived/auto-model-key-router/internal/configops"
	"github.com/Sparrived/auto-model-key-router/internal/cpaworker"
	"github.com/Sparrived/auto-model-key-router/internal/metrics"
)

func TestNativeWorkerUsageCoverage(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("托管实例不得消费 HTTP 队列") }))
	defer up.Close()
	base, _ := url.Parse(up.URL)
	port, _ := strconv.Atoi(base.Port())
	store, err := metrics.Open(filepath.Join(t.TempDir(), "usage.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	s := Server{WithQuotaHistory: func(f func(*metrics.Store)) { f(store) }}
	s.workerSpecs.Store("worker", cpaworker.Spec{ID: "worker", Port: port})
	instances := []configops.CPAInstance{{ID: "worker", BaseURL: up.URL, ManagementKey: "test", Worker: true, CollectUsage: true}}
	s.pollCPAInstances(t.Context(), instances)
	key := cpaUsageID("worker", up.URL)
	state := func() cpaPollState { v, _ := s.usagePolls.Load(key); return v.(cpaPollState) }
	push := func(f nativeUsageFrame) {
		data, err := json.Marshal(f)
		if err != nil {
			t.Fatal(err)
		}
		s.HandleWorkerUsage("worker", data)
	}
	now := time.Now().Unix()
	f := nativeUsageFrame{Session: "old", Seq: 1, At: now - 10}
	push(f)
	failed := false
	input, output := int64(40), int64(10)
	f.Event = &cpaUsageEvent{Execution: "e", AuthIndex: "a", Timestamp: time.Unix(now-8, 0), Failed: &failed, Model: "model", Tokens: &cpaUsageTokens{Input: &input, Output: &output}}
	f.At, f.Seq = now-7, 2
	push(f)
	f.Seq++
	push(f)
	if st := state(); st.status != "active" || st.since != now-10 || st.until != now-7 {
		t.Fatal("连续覆盖未延续")
	}
	f.Event = nil
	f.Dropped = 1
	f.Seq++
	push(f)
	if state().status != "error" {
		t.Fatal("背压丢失时应中断校准")
	}
	f.Seq++
	f.At = now - 6
	push(f)
	if state().since != now-6 {
		t.Fatal("断采后必须重新预热")
	}
	f.Seq += 2
	push(f)
	if state().status != "error" {
		t.Fatal("跳号没有中断覆盖")
	}
	s.HandleWorkerUsage("worker", nil)
	if state().status != "warming" {
		t.Fatal("退出未清理状态")
	}
	push(nativeUsageFrame{Session: "new", Seq: 1, At: now})
	if state().since != now {
		t.Fatal("重启后不能承接旧样本")
	}
	instances[0].CollectUsage = false
	s.pollCPAInstances(t.Context(), instances)
	f.Event = &cpaUsageEvent{Execution: "other", AuthIndex: "a", Timestamp: time.Unix(now, 0), Failed: &failed, Model: "model", Tokens: &cpaUsageTokens{Input: &input, Output: &output}}
	push(f)
	rows, err := store.CPAUsage(t.Context(), quotaSeriesID(key, "a"), now-30, now)
	if err != nil || len(rows) != 1 || rows[0].Prompt != 40 || rows[0].Completion != 10 {
		t.Fatalf("执行去重或关闭采集失败: %+v %v", rows, err)
	}
}
