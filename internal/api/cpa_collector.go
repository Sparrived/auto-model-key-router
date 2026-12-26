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
	// 托管通道只接受已授权的回调，不与同地址的 HTTP 消费器混用。
	native       bool
	session      string
	seq, dropped uint64
}

func cpaUsageID(id, base string) string {
	return quotaSeriesID("cpa-usage", id, normalizeEndpoint(base))
}

// RunCPAUsage 刷新本机回调的采集授权，并且只消费外部实例队列。
func (s *Server) RunCPAUsage(ctx context.Context) {
	if s.WithQuotaHistory == nil {
		return
	}
	tick := time.NewTicker(10 * time.Second)
	defer tick.Stop()
	for ctx.Err() == nil {
		var instances []configops.CPAInstance
		data, err := s.managementConfigData()
		if err == nil {
			instances, err = s.cpaInstances(data)
		}
		if err != nil {
			// 不能确认授权时撤销旧通道，恢复配置后重新积累覆盖。
			instances = nil
		}
		s.pollCPAInstances(ctx, instances)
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
	managed := map[string]bool{}
	for _, inst := range instances {
		if inst.Worker {
			managed[normalizeEndpoint(inst.BaseURL)] = true
			if inst.CollectUsage && inst.BaseURL != "" {
				id := cpaUsageID(inst.ID, inst.BaseURL)
				enabled[id] = true
				s.enableNativeUsage(id)
			}
		} else if inst.CollectUsage && inst.ManagementKey != "" && inst.BaseURL != "" {
			enabled[cpaUsageID(inst.ID, inst.BaseURL)] = true
		}
	}
	// 先撤销关闭的采集授权，不能等慢速外部实例完成轮询后再生效。
	s.usagePolls.Range(func(k, v any) bool {
		if !enabled[k.(string)] {
			s.usagePolls.Delete(k)
		}
		return true
	})
	var wg sync.WaitGroup
	limit := make(chan struct{}, 4)
	for _, inst := range instances {
		if inst.Worker || !inst.CollectUsage || inst.ManagementKey == "" || inst.BaseURL == "" || ctx.Err() != nil {
			continue
		}
		id := cpaUsageID(inst.ID, inst.BaseURL)
		base := normalizeEndpoint(inst.BaseURL)
		if seen[base] || managed[base] {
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
}

func (s *Server) pollCPA(ctx context.Context, client cpaManagementClient, store *metrics.Store, id string) {
	value, _ := s.usagePolls.Load(id)
	state, _ := value.(cpaPollState)
	now := time.Now().Unix()
	if state.store != store || state.native {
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
	ImageRequests        int64           `json:"image_requests,omitempty"`
	Images               *int64          `json:"images,omitempty"`
	UnknownImageRequests int64           `json:"unknown_image_requests,omitempty"`
	MissingRequests      int64           `json:"missing_requests,omitempty"`
	Requests             int64           `json:"requests"`
	Failed               int64           `json:"failed"`
	Incomplete           bool            `json:"incomplete,omitempty"`
	Usage                []capacityUsage `json:"usage"`
}

func sumCPAUsage(rows []metrics.QuotaRequest) *accountUsage {
	u := &accountUsage{Usage: []capacityUsage{}}
	for _, r := range rows {
		u.Requests += r.Count
		if r.ImageRequest || r.ImageCount != nil || isImageModel(r.Model) {
			u.ImageRequests += r.Count
			if r.ImageCount == nil || !r.Success {
				u.UnknownImageRequests += r.Count
			} else {
				if u.Images == nil {
					u.Images = new(int64)
				}
				*u.Images += *r.ImageCount
			}
		}
		if !r.Success {
			u.Failed += r.Count
		}
		if r.Incomplete {
			u.Incomplete = true
			u.MissingRequests += r.Count
		}
		u.Usage = append(u.Usage, capacityUsage{Billing: r.Billed, Model: r.Model, Prompt: r.Prompt, Completion: r.Completion, CacheRead: r.CacheRead, CacheWrite: r.CacheWrite,
			ServiceTier: r.Billing.RequestedServiceTier, EffectiveServiceTier: r.Billing.EffectiveServiceTier, ResponseServiceTier: r.Billing.ServiceTier,
			Requests: r.Count, Incomplete: r.Incomplete, Failed: !r.Success})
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
	if inst.Worker != nil && inst.Worker.State != "running" {
		state = cpaPollState{status: "warming"}
	}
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
	today, month, err := store.CPAUsagePeriods(ctx, id, start(1), start(local.Day()), now.Unix())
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
