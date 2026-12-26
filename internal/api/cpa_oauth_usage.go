package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/Sparrived/auto-model-key-router/internal/config"
	"github.com/Sparrived/auto-model-key-router/internal/quota"
)

const cpaCodexUsageURL = "https://chatgpt.com/backend-api/wham/usage"

func (a cpaAccount) canQueryOAuthUsage() bool {
	if a.Disabled || a.AuthIndex == "" || a.QuotaPluginID != "" || (a.AccountType != "" && a.AccountType != "oauth") {
		return false
	}
	return strings.EqualFold(a.Provider, "claude") || (strings.EqualFold(a.Provider, "codex") && a.chatGPTAccountID != "")
}

type oauthUsageView struct {
	identity string
	windows  []cpaQuotaWindow
}

func (a cpaAccount) usageIdentity(baseURL string) string {
	return quotaSeriesID(baseURL, a.Provider, a.AuthIndex, a.Name, a.Email, a.ProjectID, a.chatGPTAccountID, a.QuotaPluginID)
}

// 列表不会代查官方用量。只在展示副本里替换更旧的被动快照，避免复查后又显示「已耗尽」。
func (g *QuotaGuard) showLatestOAuthUsage(id, baseURL string, a *cpaAccount) {
	if g == nil || !a.canQueryOAuthUsage() || (len(a.Windows) != 0 && a.Windows[0].Source != "passive") {
		return
	}
	g.evalMu.Lock()
	obs := g.observations[cpaSubject(id, *a)]
	g.evalMu.Unlock()
	if obs.usage == nil || obs.usage.identity != a.usageIdentity(baseURL) || quota.ParseResetText(a.quotaObservedAt).After(obs.at) {
		return
	}
	// 已跨过重置点时不冒充当前值，也不回退到重置前的更老读数。
	a.Windows = nil
	now := g.now()
	for _, w := range obs.usage.windows {
		reset := quota.ParseResetText(w.ResetAt)
		if (!reset.IsZero() && !reset.After(now)) || (reset.IsZero() && now.Sub(obs.at) >= quotaFreezeFallbackTTL) {
			return
		}
	}
	a.quotaObservedAt = obs.at.UTC().Format(time.RFC3339Nano)
	a.Windows = append([]cpaQuotaWindow(nil), obs.usage.windows...)
}

// 没有额度插件的实例不能靠被动头发现提前重置。仅补查有凭据额度冷却的账号，
// 或存在关联冻结的实例（只要有一个账号已恢复，就能重新选路）。
func (g *QuotaGuard) probeRestrictedAccounts(ctx context.Context, cfg *config.RouterConfig, instances []cpaInstanceAccountReport) {
	if g.store == nil {
		return
	}
	var probes []func(context.Context)
	links, _ := instanceLinkIndex(cfg, instances)
	frozen := make(map[string]bool)
	for _, f := range g.store.Snapshot() {
		if link, ok := links[f.ProviderID]; ok && (f.Scope == "cpa_instance" || f.Scope == "upstream") {
			frozen[link.InstanceID] = true
		}
	}
	for _, instance := range instances {
		if _, enabled := effectiveQuotaFreezeThresholds(cfg, quotaFreezeScopeCPAInstance, instance.ID); !enabled || !instance.OK {
			continue
		}
		var client cpaManagementClient
		for i := range instance.Accounts {
			a := &instance.Accounts[i]
			if ctx.Err() != nil {
				return
			}
			if !a.canQueryOAuthUsage() {
				continue
			}
			if state, _ := credentialCooldown(a.Cooldowns); state != "credential_quota" && !frozen[instance.ID] {
				continue
			}
			if client.baseURL == "" {
				var ok bool
				client, ok = g.server.quotaClient(instance.ID, instance.BaseURL)
				if !ok {
					break
				}
			}
			probes = append(probes, func(ctx context.Context) { g.fillOAuthUsage(ctx, client, a) })
		}
	}
	runCPAQuotaChecks(ctx, probes)
}

// 仅向固定的官方用量端点查询，由 CPA 代入自己的令牌和出口。查询失败时保留原始被动信号。
func (g *QuotaGuard) fillOAuthUsage(ctx context.Context, client cpaManagementClient, a *cpaAccount) {
	codex := strings.EqualFold(a.Provider, "codex")
	target, headers := cpaClaudeOAuthUsageURL, claudeOAuthHeaders()
	if codex {
		target, headers = cpaCodexUsageURL, codexUsageHeaders(a.chatGPTAccountID)
	}
	started := g.now().UTC().Format(time.RFC3339Nano)
	response, err := client.callUpstream(ctx, a.AuthIndex, http.MethodGet, target, headers, "")
	if err != nil || response.StatusCode != http.StatusOK {
		return
	}
	windows, complete := oauthUsageWindows([]byte(response.Body), codex)
	if len(windows) != 0 {
		for i := range windows {
			windows[i].ObservedAt = started
			windows[i].WindowMinutes = capacityMinutes(windows[i])
		}
		a.Windows, a.quotaIncomplete, a.quotaObservedAt = windows, !complete, started
	}
}

// 两种用量接口都返回已用百分数。漏报某个窗口时仍能识别明确的耗尽，不能反过来证明可用。
func oauthUsageWindows(body []byte, codex bool) ([]cpaQuotaWindow, bool) {
	var windows []cpaQuotaWindow
	add := func(key, name string, used *float64, reset string) {
		if used == nil || *used < 0 || *used > 100 {
			return
		}
		windows = append(windows, cpaQuotaWindow{
			Key: key, Window: name, Label: quota.Label(name), Source: "quota",
			Remaining: (100 - *used) / 100, ResetAt: quotaTimeText(reset),
		})
	}
	if codex {
		type bucket struct {
			Used    *float64    `json:"used_percent"`
			Seconds int         `json:"limit_window_seconds"`
			Reset   json.Number `json:"reset_at"`
		}
		var usage struct {
			Limit struct {
				Primary   bucket `json:"primary_window"`
				Secondary bucket `json:"secondary_window"`
				Allowed   *bool  `json:"allowed"`
				Reached   bool   `json:"limit_reached"`
			} `json:"rate_limit"`
		}
		if json.Unmarshal(body, &usage) != nil {
			return nil, false
		}
		limit := usage.Limit
		for i, b := range []bucket{limit.Primary, limit.Secondary} {
			name := map[int]string{18000: "5h", 604800: "7d", 86400: "24h"}[b.Seconds]
			if name != "" {
				add([]string{"codex/primary", "codex/secondary"}[i], name, b.Used, b.Reset.String())
			}
		}
		return windows, len(windows) == 2 && !limit.Reached && (limit.Allowed == nil || *limit.Allowed)
	}
	type bucket struct {
		Used  *float64 `json:"utilization"`
		Reset string   `json:"resets_at"`
	}
	var usage struct {
		FiveHour bucket `json:"five_hour"`
		SevenDay bucket `json:"seven_day"`
	}
	if json.Unmarshal(body, &usage) != nil {
		return nil, false
	}
	add("claude/5h", "5h", usage.FiveHour.Used, usage.FiveHour.Reset)
	add("claude/7d", "7d", usage.SevenDay.Used, usage.SevenDay.Reset)
	return windows, len(windows) == 2
}
