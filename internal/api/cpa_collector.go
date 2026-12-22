package api

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/Sparrived/auto-model-key-router/internal/configops"
	"github.com/Sparrived/auto-model-key-router/internal/metrics"
)

// 连续覆盖只在当前进程、同一指标库内有效。重启、断采和换库后重新预热。
type cpaPollState struct {
	status                string
	since, until, checked int64
	store                 *metrics.Store
	retention             int64
}

func cpaUsageID(id, base string) string {
	return quotaSeriesID("cpa-usage", id, normalizeEndpoint(base))
}

// RunCPAUsage 是唯一消费入口；不从看板、冻结评估或请求热路径出队。
func (s *Server) RunCPAUsage(ctx context.Context) {
	if s.WithQuotaHistory == nil {
		return
	}
	tick := time.NewTicker(10 * time.Second)
	defer tick.Stop()
	for ctx.Err() == nil {
		data, err := s.managementConfigData()
		if err == nil {
			if instances, err := s.cpaInstances(data); err == nil {
				s.pollCPAInstances(ctx, instances)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (s *Server) pollCPAInstances(ctx context.Context, instances []configops.CPAInstance) {
	enabled := map[string]bool{}
	seen := map[string]bool{}
	var wg sync.WaitGroup
	limit := make(chan struct{}, 4)
	for _, inst := range instances {
		if !inst.CollectUsage || inst.ManagementKey == "" || inst.BaseURL == "" || ctx.Err() != nil {
			continue
		}
		id := cpaUsageID(inst.ID, inst.BaseURL)
		enabled[id] = true
		base := normalizeEndpoint(inst.BaseURL)
		if seen[base] {
			s.usagePolls.Store(id, cpaPollState{status: "error"})
			continue
		}
		seen[base] = true
		limit <- struct{}{}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-limit }()
			s.WithQuotaHistory(func(store *metrics.Store) {
				client := cpaManagementClient{baseURL: inst.BaseURL, key: inst.ManagementKey, http: cpaHTTPClient}
				s.pollCPA(ctx, client, store, id)
			})
		}()
	}
	wg.Wait()
	s.usagePolls.Range(func(k, v any) bool {
		if !enabled[k.(string)] {
			s.usagePolls.Delete(k)
		}
		return true
	})
}

func (s *Server) pollCPA(ctx context.Context, client cpaManagementClient, store *metrics.Store, id string) {
	value, _ := s.usagePolls.Load(id)
	state, _ := value.(cpaPollState)
	now := time.Now().Unix()
	if state.store != store {
		state = cpaPollState{store: store}
	}
	// 失败限频，尤其避免错误管理密钥重复触发 CPA 的鉴权封禁。
	if state.status != "active" && now-state.checked < 60 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	fail := func(err error) {
		status := "error"
		var httpErr *cpaManagementError
		if errors.As(err, &httpErr) && httpErr.status == http.StatusNotFound {
			status = "unsupported"
		}
		s.usagePolls.Store(id, cpaPollState{status: status, store: store, checked: now})
	}
	if now-state.checked >= 60 {
		var cfg struct {
			Observability struct {
				Usage struct {
					Enabled   *bool `json:"usage-statistics-enabled"`
					Retention int64 `json:"redis-usage-queue-retention-seconds"`
				} `json:"usage"`
			} `json:"observability"`
		}
		if err := client.do(ctx, http.MethodGet, "/v8/management/config", nil, &cfg); err != nil {
			fail(err)
			return
		}
		u := cfg.Observability.Usage
		if u.Enabled == nil || !*u.Enabled {
			status := "off"
			if u.Enabled == nil {
				status = "unsupported"
			}
			s.usagePolls.Store(id, cpaPollState{status: status, store: store, checked: now})
			return
		}
		state.checked = now
		state.retention = u.Retention
		if state.retention <= 0 {
			state.retention = 60
		}
	}
	if _, err := collectCPAUsage(ctx, client, store, id); err != nil {
		fail(err)
		return
	}
	if state.until == 0 || now < state.until || now-state.until >= min(30, state.retention) {
		state.since = now
	}
	state.status = "active"
	state.until = now
	s.usagePolls.Store(id, state)
}

type accountUsage struct {
	Requests   int64           `json:"requests"`
	Failed     int64           `json:"failed"`
	Incomplete bool            `json:"incomplete,omitempty"`
	Usage      []capacityUsage `json:"usage"`
}

func sumCPAUsage(rows []metrics.QuotaRequest) *accountUsage {
	u := &accountUsage{Usage: []capacityUsage{}}
	for _, r := range rows {
		u.Requests += r.Count
		if !r.Success {
			u.Failed += r.Count
		}
		if r.Incomplete {
			u.Incomplete = true
		}
		u.Usage = append(u.Usage, capacityUsage{Model: r.Model, Prompt: r.Prompt, Completion: r.Completion, CacheRead: r.CacheRead, CacheWrite: r.CacheWrite})
	}
	return u
}

func (s *Server) accountStats(ctx context.Context, store *metrics.Store, inst *cpaInstanceAccountReport, now time.Time, display bool) cpaPollState {
	if !inst.collectUsage {
		inst.UsageStatus = "disabled"
		return cpaPollState{}
	}
	id := cpaUsageID(inst.ID, inst.BaseURL)
	value, _ := s.usagePolls.Load(id)
	state, _ := value.(cpaPollState)
	if state.store != store && state.status != "error" {
		state = cpaPollState{status: "warming"}
	}
	if state.status == "active" && now.Unix()-state.until >= min(30, state.retention) {
		state.status = "error"
	}
	inst.UsageStatus = state.status
	if !display || !inst.OK || len(inst.Accounts) == 0 {
		return state
	}
	local := now.In(metrics.BeijingTZ())
	start := func(day int) int64 {
		return time.Date(local.Year(), local.Month(), day, 0, 0, 0, 0, local.Location()).Unix() - 1
	}
	today, err := store.CPAUsageTotals(ctx, id, start(local.Day()), now.Unix())
	if err != nil {
		inst.UsageStatus = "error"
		return state
	}
	month, err := store.CPAUsageTotals(ctx, id, start(1), now.Unix())
	if err != nil {
		inst.UsageStatus = "error"
		return state
	}
	counts := map[string]int{}
	for _, a := range inst.Accounts {
		counts[a.AuthIndex]++
	}
	for i := range inst.Accounts {
		a := &inst.Accounts[i]
		if a.AuthIndex == "" || counts[a.AuthIndex] != 1 {
			continue
		}
		key := quotaSeriesID(id, a.AuthIndex)
		if state.status == "active" || len(today[key]) > 0 {
			a.UsageToday = sumCPAUsage(today[key])
		}
		if state.status == "active" || len(month[key]) > 0 {
			a.UsageMonth = sumCPAUsage(month[key])
		}
	}
	return state
}
