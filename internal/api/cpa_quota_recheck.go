package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Sparrived/auto-model-key-router/internal/canonical"
	"github.com/Sparrived/auto-model-key-router/internal/quota"
)

// 额度是否可用、AMKR 是否解冻、CPA 是否清除了冷却是三件独立的事。
type cpaQuotaRecheck struct {
	Quota    string `json:"quota"`
	Routing  string `json:"routing"`
	Released int    `json:"released"`
	Retrying bool   `json:"retrying,omitempty"`
}

const cpaRecheckBudget = 5 * time.Second

// 额度补查和冷却复核共用原有的并发上限。每个账号拿到名额后再计时，慢账号不能耗尽队尾的预算。
func runCPAQuotaChecks(ctx context.Context, checks []func(context.Context)) {
	var wait sync.WaitGroup
	defer wait.Wait()
	slots := make(chan struct{}, cpaQuotaConcurrency)
	for _, check := range checks {
		select {
		case <-ctx.Done():
			return
		case slots <- struct{}{}:
		}
		wait.Add(1)
		go func() {
			defer wait.Done()
			defer func() { <-slots }()
			probe, cancel := context.WithTimeout(ctx, cpaRecheckBudget)
			defer cancel()
			check(probe)
		}()
	}
}

func (s *Server) handleRecheckCPAQuota(w http.ResponseWriter, r *http.Request) {
	s.run(w, http.StatusOK, func() (*canonical.Value, error) {
		id := r.PathValue("instance_id")
		client, err := s.cpaClientForInstance(r, id)
		if err != nil {
			return nil, err
		}
		payload, _, err := decodePayload(r, specCPAAccountRoutingReset, false)
		if err != nil {
			return nil, err
		}
		index := strings.TrimSpace(payload.Lookup("auth_index").StringValue())
		if index == "" {
			return nil, httpErrorf(422, "auth_index 不能为空")
		}
		unlock := lockCPAResetCreditUse(id, index)
		defer unlock()
		account, err := client.quotaAccount(r.Context(), index)
		if err != nil {
			return nil, err
		}
		return canonicalFromAny(s.recheckCPAQuota(r.Context(), id, client, account))
	})
}

func (client cpaManagementClient) quotaAccount(ctx context.Context, index string) (cpaAccount, error) {
	ctx, cancel := context.WithTimeout(ctx, cpaRecheckBudget)
	defer cancel()
	var page cpaAuthFilesPage
	if err := client.do(ctx, http.MethodGet, "/v8/management/credentials", nil, &page); err != nil {
		return cpaAccount{}, httpErrorf(http.StatusBadGateway, "读取 CPA 账号清单失败")
	}
	return page.quotaAccount(index)
}

func (page cpaAuthFilesPage) quotaAccount(index string) (cpaAccount, error) {
	var account cpaAccount
	enabled := 0
	for _, file := range page.Files {
		if !file.Disabled {
			enabled++
		}
		if file.AuthIndex == index {
			if account.AuthIndex != "" {
				return cpaAccount{}, httpErrorf(http.StatusConflict, "该实例下的账号标识 %s 不唯一", index)
			}
			account = cpaAccountFromFile(file)
		}
	}
	if account.AuthIndex == "" {
		return cpaAccount{}, httpErrorf(http.StatusNotFound, "该实例下没有账号 %s", index)
	}
	account.soleEnabled = !account.Disabled && enabled == 1
	return account, nil
}

// 调用方持有账号锁。不能将单账号读数当成完整报告，尤其不能因这一个账号受限就冻结整个实例。
func (s *Server) recheckCPAQuota(ctx context.Context, id string, client cpaManagementClient, account cpaAccount) cpaQuotaRecheck {
	result := cpaQuotaRecheck{Quota: "unknown", Routing: "unknown"}
	g := s.QuotaGuard
	if account.Disabled || !g.enabled() || g.store == nil {
		result.Quota = "disabled"
		return result
	}
	if _, enabled := effectiveQuotaFreezeThresholds(g.currentConfig(), quotaFreezeScopeCPAInstance, id); !enabled {
		result.Quota = "disabled"
		return result
	}
	probe, cancel := context.WithTimeout(ctx, cpaRecheckBudget)
	defer cancel()
	if account.canQueryOAuthUsage() {
		g.fillOAuthUsage(probe, client, &account)
	} else if account.SupportsQuota && account.QuotaPluginID != "" {
		accounts := []cpaAccount{account}
		s.fillQuotaWindows(probe, client, accounts)
		account = accounts[0]
	}
	if probe.Err() != nil || len(account.Windows) == 0 || account.Windows[0].Source != "quota" {
		return result
	}
	g.evalMu.Lock()
	cfg := g.currentConfig()
	policy := effectiveQuotaFreezePolicy(cfg, quotaFreezeScopeCPAInstance, id)
	if cfg == nil || cfg.QuotaFreezeIntervalSeconds <= 0 || !policy.Enabled {
		result.Quota = "disabled"
	} else {
		instance := cpaInstanceAccountReport{ID: id, BaseURL: client.baseURL}
		decision := g.instanceDecisionLocked(instance, []cpaAccount{account}, policy.Thresholds, g.now())
		switch {
		case decision.available:
			result.Quota = "available"
			result.Released = g.applyInstanceLocked(cfg, instance, decision, 1, policy)
		case decision.trigger != "":
			result.Quota = "limited"
			if account.soleEnabled {
				g.applyInstanceLocked(cfg, instance, decision, 1, policy)
			}
		}
	}
	g.evalMu.Unlock()
	if result.Quota == "available" {
		// 清单复核和清除不挤占现场探测时间，也不能脱离原调用的取消信号。
		routing, stop := context.WithTimeout(ctx, cpaRecheckBudget)
		defer stop()
		result.Routing = g.recoverCPACooldown(routing, id, client, account)
	}
	return result
}

// 普通 429 也会被 CPA 映射成 quota。账号级接口只能在所有冷却都明确来自凭据额度时调用。
// 同时返回截止时间，便于写入前识别探测途中刚出现的新一轮冷却。
func credentialCooldown(raw json.RawMessage) (string, time.Time) {
	var items []struct {
		Scope      string    `json:"scope"`
		Reason     string    `json:"reason"`
		RetryAt    time.Time `json:"retry_at"`
		HTTPStatus int       `json:"http_status"`
	}
	if json.Unmarshal(raw, &items) != nil || items == nil {
		return "unknown", time.Time{}
	}
	if len(items) == 0 {
		return "none", time.Time{}
	}
	var deadline time.Time
	for _, item := range items {
		if item.Reason != "credential_quota" || (item.HTTPStatus != 0 && item.HTTPStatus != 429) ||
			(item.Scope != "credential" && item.Scope != "model") || item.RetryAt.IsZero() {
			return "manual", time.Time{}
		}
		if item.Scope == "credential" {
			deadline = item.RetryAt
		}
	}
	if deadline.IsZero() {
		return "manual", time.Time{}
	}
	return "credential_quota", deadline
}

func (g *QuotaGuard) recoverCPACooldown(ctx context.Context, id string, client cpaManagementClient, account cpaAccount) string {
	state, deadline := credentialCooldown(account.Cooldowns)
	if state != "credential_quota" {
		return state
	}
	if !deadline.After(g.now()) || !cpaResetCreditsSupported(account.Provider) {
		return "manual"
	}
	// 探测会花时间，重读清单，避免清掉期间新增的限流或已停用、被替换的凭据。
	fresh, err := client.quotaAccount(ctx, account.AuthIndex)
	if err != nil {
		return "unknown"
	}
	if fresh.Disabled || fresh.usageIdentity(client.baseURL) != account.usageIdentity(client.baseURL) {
		return "manual"
	}
	state, current := credentialCooldown(fresh.Cooldowns)
	if state != "credential_quota" {
		return state
	}
	thresholds, enabled := effectiveQuotaFreezeThresholds(g.currentConfig(), quotaFreezeScopeCPAInstance, id)
	if !current.Equal(deadline) || !deadline.After(g.now()) || !g.enabled() || !enabled ||
		len(quota.TriggerWindows(quotaWindowsFromCPA(account.Windows), thresholds)) != 0 {
		return "manual"
	}
	var response struct {
		Status    string `json:"status"`
		AuthIndex string `json:"auth_index"`
	}
	// 最后再核对一次：等待账号锁或重读清单期间，可能已有新信号证明额度再次用尽。
	if !g.quotaStillAvailable(id, account) {
		return "manual"
	}
	if err := client.do(ctx, http.MethodPost, "/v8/management/routing/cooldown/reset",
		map[string]string{"auth_index": account.AuthIndex}, &response); err != nil || response.Status != "ok" || response.AuthIndex != account.AuthIndex {
		return "failed"
	}
	return "cleared"
}

func (g *QuotaGuard) quotaStillAvailable(id string, account cpaAccount) bool {
	at, err := time.Parse(time.RFC3339Nano, account.quotaObservedAt)
	g.evalMu.Lock()
	defer g.evalMu.Unlock()
	obs := g.observations[cpaSubject(id, account)]
	return err == nil && obs.available && obs.at.Equal(at)
}

// 延迟执行时重新解析实例，不能持有过期密钥或把旧实例的结论套到新地址上。
func (s *Server) quotaClient(id, baseURL string) (cpaManagementClient, bool) {
	data, err := s.managementConfigData()
	if err != nil {
		return cpaManagementClient{}, false
	}
	instances, err := s.cpaInstances(data)
	if err == nil {
		for _, inst := range instances {
			if inst.ID == id && inst.BaseURL == baseURL && baseURL != "" && inst.ManagementKey != "" {
				return s.instanceClient(inst), true
			}
		}
	}
	return cpaManagementClient{}, false
}

// 巡检只复用本轮已有的现场额度；无明确额度冷却的账号不再发请求。
func (g *QuotaGuard) recoverCPACooldowns(ctx context.Context, instances []cpaInstanceAccountReport) {
	var checks []func(context.Context)
	for _, instance := range instances {
		if !instance.OK {
			continue
		}
		var client cpaManagementClient
		for _, a := range instance.Accounts {
			if ctx.Err() != nil {
				return
			}
			if a.Disabled || a.AuthIndex == "" || a.quotaIncomplete || len(a.Windows) == 0 || a.Windows[0].Source != "quota" {
				continue
			}
			if state, _ := credentialCooldown(a.Cooldowns); state != "credential_quota" {
				continue
			}
			if !g.quotaStillAvailable(instance.ID, a) {
				continue
			}
			if client.baseURL == "" {
				var ok bool
				client, ok = g.server.quotaClient(instance.ID, instance.BaseURL)
				if !ok {
					break
				}
			}
			checks = append(checks, func(ctx context.Context) {
				unlock := lockCPAResetCreditUse(instance.ID, a.AuthIndex)
				defer unlock()
				if g.recoverCPACooldown(ctx, instance.ID, client, a) == "failed" {
					g.logger.Warn("额度已恢复，CPA 冷却未能清除", "instance", instance.ID, "auth_index", a.AuthIndex)
				}
			})
		}
	}
	runCPAQuotaChecks(ctx, checks)
}

type cpaRecheckTarget struct {
	id, baseURL, index, identity string
	start, deadline              time.Time
}

func (check cpaQuotaRecheck) shouldRecheck(a cpaAccount) bool {
	if check.Quota == "limited" || check.Quota == "unknown" {
		return (a.SupportsQuota && a.QuotaPluginID != "") || a.canQueryOAuthUsage()
	}
	// 只有已确认的凭据额度冷却才值得再复核。旧版没有冷却明细、混合限流等都不重试。
	state, _ := credentialCooldown(a.Cooldowns)
	return check.Quota == "available" && state == "credential_quota" && (check.Routing == "failed" || check.Routing == "unknown")
}

func (g *QuotaGuard) scheduleRechecks(id, baseURL string, a cpaAccount) bool {
	if !g.enabled() {
		return false
	}
	_, deadline := credentialCooldown(a.Cooldowns)
	target := cpaRecheckTarget{
		id: id, baseURL: baseURL, index: a.AuthIndex, identity: a.usageIdentity(baseURL),
		start: time.Now(), deadline: deadline,
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	select {
	case g.rechecks <- target:
		return true
	default:
		return false
	}
}

// 不重复消费。复查从清单开始，不重放上一次清除请求；凭据或冷却周期变化即交还常规巡检。
func (g *QuotaGuard) retryCPAQuota(ctx context.Context, target cpaRecheckTarget) {
	for _, delay := range []time.Duration{5 * time.Second, 15 * time.Second, 30 * time.Second} {
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Until(target.start.Add(delay))):
		}
		client, ok := g.server.quotaClient(target.id, target.baseURL)
		if !ok || !g.enabled() {
			return
		}
		unlock := lockCPAResetCreditUse(target.id, target.index)
		a, err := client.quotaAccount(ctx, target.index)
		if err != nil {
			unlock()
			continue
		}
		_, deadline := credentialCooldown(a.Cooldowns)
		if a.Disabled || a.usageIdentity(target.baseURL) != target.identity || (!deadline.IsZero() && !deadline.Equal(target.deadline)) {
			unlock()
			return
		}
		result := g.server.recheckCPAQuota(ctx, target.id, client, a)
		unlock()
		if !result.shouldRecheck(a) {
			return
		}
	}
}
