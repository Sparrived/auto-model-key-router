package api

import (
	"strings"
	"time"

	"github.com/Sparrived/auto-model-key-router/internal/config"
	"github.com/Sparrived/auto-model-key-router/internal/quota"
)

// CPA 以实例和凭据为单位，直连订阅以供应商和 Key 为单位。不能用展示名跨账号合并。
type quotaSubject struct {
	instance string
	provider string
	account  string
}

func cpaSubject(instance string, a cpaAccount) quotaSubject {
	return quotaSubject{instance: instance, account: firstNonEmpty(a.AuthIndex, a.Name)}
}

// 记录采集起点和仍需证明恢复的窗口。新读数可立即再次触发冻结。
type quotaObservation struct {
	at        time.Time
	blocked   map[quotaWindowID]quota.Window
	available bool
	usage     *oauthUsageView // 只用于展示，不把上次的主动复查当成本轮采集结果。
}

type quotaWindowID struct{ group, kind string }

func windowID(w quota.Window) quotaWindowID {
	// 现场插件的 Key 是数组下标，重排后会变；响应头和插件也可能分别写 weekly 和 7d。
	return quotaWindowID{w.Group, firstNonEmpty(quota.WindowKind(w), strings.ToLower(w.Raw), w.Key)}
}

func (g *QuotaGuard) recordLimitedLocked(subject quotaSubject, at time.Time, triggered []quota.Window) {
	obs := g.observations[subject]
	if obs.blocked == nil {
		obs.blocked = make(map[quotaWindowID]quota.Window)
	}
	for _, w := range triggered {
		if w.ResetAt.IsZero() {
			w.ResetAt = g.now().Add(quotaFreezeFallbackTTL)
		}
		obs.blocked[windowID(w)] = w
	}
	obs.at, obs.available, obs.usage = at, false, nil
	g.observations[subject] = obs
}

// observeLocked 要求持有 evalMu。没有读到窗口不是恢复，部分读数仍可证明某一窗口耗尽。
func (g *QuotaGuard) observeLocked(subject quotaSubject, observed string, readings []cpaQuotaWindow, incomplete bool, thresholds quota.Thresholds) (string, []quota.Window) {
	if len(readings) == 0 {
		return "unknown", nil
	}
	obs := g.observations[subject]
	stamp := firstNonEmpty(observed, readings[0].ObservedAt)
	at := quota.ParseResetText(stamp)
	passive := readings[0].Source == "passive"
	if passive && !obs.at.IsZero() && (stamp == "" || at.Equal(obs.at)) {
		// 甲先耗尽、乙后耗尽时，甲的被动快照可能没有更新。只复用仍有效的限制，
		// 不重置兜底计时器，也绝不从已恢复的账号上重建限制。
		var pending []quota.Window
		for _, w := range obs.blocked {
			if w.ResetAt.After(g.now()) && quota.TriggerKind(w, thresholds) != "" {
				pending = append(pending, w)
			}
		}
		if len(pending) > 0 {
			return "limited", pending
		}
		return "unknown", nil
	}
	if at.IsZero() {
		// 兼容旧 CPA 首次上报的无时间戳限制，绝不允许它覆盖后来的现场结果。
		if stamp != "" || (!passive && readings[0].Source != "") {
			return "unknown", nil
		}
		at = g.now()
	}
	if at.Before(obs.at) || (passive && at.After(g.now())) {
		return "unknown", nil
	}
	windows := quotaWindowsFromCPA(readings)
	triggered := quota.TriggerWindows(windows, thresholds)
	if len(triggered) == 0 {
		// 历史响应头只能用于提示限制；不能把旧快照或残缺的读数当作恢复证明。
		if passive || incomplete {
			return "unknown", nil
		}
	} else if _, ok := freezeExpiresAt(g.now(), triggered); !ok {
		return "unknown", nil
	}
	for id, old := range obs.blocked {
		if !old.ResetAt.After(at) {
			continue
		}
		covered := false
		for _, w := range windows {
			// 响应头无分组，允许现场窗口补证；已知组名则必须匹配。
			if key := windowID(w); key.kind == id.kind && (id.group == "" || key.group == id.group) &&
				(w.ResetAt.IsZero() || w.ResetAt.After(at)) {
				covered = true
				break
			}
		}
		if !passive && !incomplete && covered {
			continue
		}
		if len(triggered) == 0 {
			return "unknown", nil
		}
		// 短窗口再次受限但周窗口漏报时，不能提前缩短原有的硬冻结。
		triggered = append(triggered, old)
	}
	if len(triggered) > 0 {
		// 验证整份快照后再替换，避免半份读数在返回 unknown 前删掉部分受限窗口。
		g.observations[subject] = quotaObservation{}
		g.recordLimitedLocked(subject, at, triggered)
		return "limited", triggered
	}
	for _, w := range windows {
		if !w.ResetAt.IsZero() && !w.ResetAt.After(at) {
			return "unknown", nil
		}
	}
	g.observations[subject] = quotaObservation{at: at, available: true}
	return "available", nil
}

func (g *QuotaGuard) observeCPALocked(instance, baseURL string, a cpaAccount, thresholds quota.Thresholds) (string, []quota.Window) {
	if a.Disabled {
		return "disabled", nil
	}
	if a.QuotaError != "" || (a.SupportsQuota && len(a.Windows) > 0 && a.Windows[0].Source == "passive") {
		// 插件失败或没回窗口时，展示层可以回退到被动条形图，判定层保持原状。
		return "unknown", nil
	}
	subject := cpaSubject(instance, a)
	state, triggered := g.observeLocked(subject, a.quotaObservedAt, a.Windows, a.quotaIncomplete, thresholds)
	if state != "unknown" && !a.quotaIncomplete && a.canQueryOAuthUsage() && a.Windows[0].Source == "quota" {
		obs := g.observations[subject]
		obs.usage = &oauthUsageView{identity: a.usageIdentity(baseURL), windows: append([]cpaQuotaWindow(nil), a.Windows...)}
		g.observations[subject] = obs
	}
	return state, triggered
}

type instanceQuotaDecision struct {
	available bool
	account   string
	window    quota.Window
	trigger   string
	expiresAt time.Time
}

// 账号内要等所有受限窗口恢复，账号间只要有一个可用。原因独立选取，硬耗尽不能被白名单绕过。
func (g *QuotaGuard) instanceDecisionLocked(instance cpaInstanceAccountReport, enabled []cpaAccount, thresholds quota.Thresholds, now time.Time) instanceQuotaDecision {
	var decision instanceQuotaDecision
	limited := 0
	for _, account := range enabled {
		state, triggered := g.observeCPALocked(instance.ID, instance.BaseURL, account, thresholds)
		if state == "available" {
			decision.available = true
		}
		if state != "limited" {
			continue
		}
		limited++
		deadline, _ := freezeExpiresAt(now, triggered)
		first := decision.expiresAt.IsZero() || deadline.Before(decision.expiresAt)
		if first {
			decision.expiresAt = deadline
		}
		kind := triggerKindForWindows(triggered, thresholds)
		if decision.trigger == "" || (kind == "hard" && decision.trigger != "hard") || (first && kind == decision.trigger) {
			decision.trigger = kind
			decision.account = accountLabel(account)
			decision.window = reasonWindowForTrigger(triggered, thresholds, kind)
		}
	}
	if limited != len(enabled) {
		// 一个明确健康的账号足以推翻「全部受限」，只有未知和耗尽则不改现状。
		return instanceQuotaDecision{available: decision.available}
	}
	return decision
}

// 定向复查与全量巡检共用实例判定的落地逻辑。不能把局部报告传给 ApplyReport，否则会清理其它实例。
func (g *QuotaGuard) applyInstanceLocked(cfg *config.RouterConfig, instance cpaInstanceAccountReport, d instanceQuotaDecision, count int, policy quotaFreezeEffectivePolicy) int {
	if !d.available && d.trigger == "" {
		return 0
	}
	baseURL := normalizeEndpoint(instance.BaseURL)
	w := d.window
	threshold := windowTriggerThreshold(w, policy.Thresholds, d.trigger)
	changed := 0
	for _, provider := range cfg.Providers {
		if baseURL == "" || normalizeEndpoint(provider.BaseURL) != baseURL {
			continue
		}
		for _, key := range provider.Keys {
			if d.available {
				if f, ok := g.store.Get(provider.ID, key.Name); ok && (f.InstanceID == "" || f.InstanceID == instance.ID) {
					changed += g.releaseFreeze(provider.ID, key.Name, "cpa_instance", "upstream")
				}
				continue
			}
			if !key.Enabled {
				continue
			}
			changed += g.upsertFreeze(quota.Freeze{
				ProviderID: provider.ID, KeyName: key.Name, Vendor: instanceLabel(instance),
				Scope: "cpa_instance", Source: "account_resource", Account: d.account, InstanceID: instance.ID,
				WindowKey: w.Key, WindowLabel: w.Label, Remaining: w.Remaining, Status: w.Status,
				Trigger: d.trigger, Threshold: threshold, Whitelist: policy.Whitelist,
				ResetAt: w.ResetAt, FrozenAt: g.now(), ExpiresAt: d.expiresAt,
				Reason: instanceTriggeredReason(instance, count, w, d.trigger, threshold),
			})
		}
	}
	return changed
}
