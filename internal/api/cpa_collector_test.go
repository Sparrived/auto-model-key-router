package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sparrived/auto-model-key-router/internal/configops"
	"github.com/Sparrived/auto-model-key-router/internal/metrics"
)

func TestCPACollectorToMultiAccountCapacity(t *testing.T) {
	store, err := metrics.Open(filepath.Join(t.TempDir(), "usage.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	s := &Server{WithQuotaHistory: func(f func(*metrics.Store)) { f(store) }}
	now := time.Now().UTC().Truncate(time.Second).Add(-time.Second)
	var pops atomic.Int32
	var enabled atomic.Bool
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v8/management/config":
			fmt.Fprintf(w, `{"observability":{"usage":{"usage-statistics-enabled":%t}}}`, enabled.Load())
		case "/v8/management/observability/usage/queue":
			pops.Add(1)
			fmt.Fprint(w, "[")
			for i := 0; i < 6; i++ {
				if i > 0 {
					fmt.Fprint(w, ",")
				}
				fmt.Fprintf(w, `{"execution_id":"e%d","auth_index":"%d","model":"test","timestamp":%q,"failed":false,"tokens":{"input_tokens":%d,"output_tokens":10}}`, i, i%2, now.Add(time.Duration(-9+3*(i/2))*time.Minute).Format(time.RFC3339), 90+100*(i%2))
			}
			fmt.Fprint(w, "]")
		default:
			t.Errorf("未知路径 %s", r.URL.Path)
		}
	}))
	defer up.Close()
	instances := []configops.CPAInstance{{ID: "i", BaseURL: up.URL, ManagementKey: "test"}}
	s.pollCPAInstances(t.Context(), instances)
	instances[0].CollectUsage = true
	s.pollCPAInstances(t.Context(), instances)
	if pops.Load() != 0 {
		t.Fatal("未开启时不能出队")
	}
	enabled.Store(true)
	id := cpaUsageID("i", up.URL)
	s.usagePolls.Delete(id)
	s.pollCPAInstances(t.Context(), instances)
	value, _ := s.usagePolls.Load(id)
	state := value.(cpaPollState)
	if state.status != "active" || pops.Load() != 1 {
		t.Fatalf("未正常采集: %s", state.status)
	}
	// 模拟已经持续运行 11 分钟，不等待真实时钟。
	state.since = now.Unix() - 660
	s.usagePolls.Store(id, state)
	inst := cpaInstanceAccountReport{ID: "i", BaseURL: up.URL, OK: true, collectUsage: true, Accounts: []cpaAccount{{AuthIndex: "0"}, {AuthIndex: "1"}}}
	report := cpaAccountsReport{Instances: []cpaInstanceAccountReport{inst}}
	for i := 0; i < 3; i++ {
		for j := range inst.Accounts {
			a := &inst.Accounts[j]
			a.quotaObservedAt = now.Add(time.Duration(-10+i*5) * time.Minute).Format(time.RFC3339)
			a.Windows = []cpaQuotaWindow{{Window: "5h", Key: "quota/0/0", Source: "quota", Remaining: .9 - .1*float64(i), ResetAt: now.Add(time.Hour).Format(time.RFC3339)}}
		}
		s.trackQuota(t.Context(), report, i == 2)
	}
	for i, a := range inst.Accounts {
		if c := a.Windows[0].Forecast.Capacity; c == nil || c.TotalTokens != int64(1500*(i+1)) || c.Requests != 3 {
			t.Fatalf("账号 %d 归属错误: %+v", i, c)
		}
	}
	state.until = now.Unix() - 60
	s.usagePolls.Store(id, state)
	s.trackQuota(t.Context(), report, true)
	if report.Instances[0].UsageStatus != "error" || inst.Accounts[0].Windows[0].Forecast.Capacity.Status == "estimated" || pops.Load() != 1 {
		t.Fatal("断采后不能继续估算，看板不得出队")
	}
}
