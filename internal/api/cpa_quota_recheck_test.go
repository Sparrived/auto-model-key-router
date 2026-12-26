package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestEarlyResetRequiresAllBlockedWindowsAndRejectsSlowResponses(t *testing.T) {
	f := newQuotaGuardFixture(t, `{"go-a":{"base_url":"https://opencode.ai/zen/go/v1","keys":{"key-1":{"api_key":"sk-1"}}}}`, `{}`, "")
	start := f.Clock.Now()
	short := quotaWindow("5h", "5 小时", 0, "", start.Add(time.Hour).Format(time.RFC3339))
	week := quotaWindow("7d", "一周", 0, "", start.Add(48*time.Hour).Format(time.RFC3339))
	apply := func(at time.Time, windows ...cpaQuotaWindow) {
		r := subscriptionReport(true, windows...)
		r.Subscriptions[0].ObservedAt = at.Format(time.RFC3339Nano)
		f.Guard.ApplyReport(r)
	}
	apply(start, short, week)
	f.Clock.Advance(time.Second)
	short.Remaining, week.Remaining = 0.43, 0.65
	apply(f.Clock.Now(), short)
	apply(f.Clock.Now(), week)
	if !f.Store.IsFrozen("go-a", "key-1") {
		t.Fatal("不能拼接两次缺失不同窗口的读数解冻")
	}
	apply(f.Clock.Now(), short, week)
	if f.Store.IsFrozen("go-a", "key-1") || f.Store.Suppressed("go-a", "key-1") {
		t.Fatal("重置时间不变且未回满也应解冻，不能建立手工抑制")
	}
	week.Remaining = 0
	apply(start, week)
	f.Guard.ObserveUpstreamQuotaAt("go-a", "key-1", hardAnthropicHeaders(), start)
	drainSignal(t, f.Guard)
	if f.Store.IsFrozen("go-a", "key-1") {
		t.Fatal("重置前的慢响应或旧页面快照重新冻结了 Key")
	}
	f.Clock.Advance(time.Second)
	f.Guard.ObserveUpstreamQuotaAt("go-a", "key-1", hardAnthropicHeaders(), f.Clock.Now())
	drainSignal(t, f.Guard)
	if !f.Store.IsFrozen("go-a", "key-1") {
		t.Fatal("重置后真实耗尽仍须立即冻结")
	}
}

func TestQuotaAccountsExhaustedAtDifferentTimes(t *testing.T) {
	f := newQuotaGuardFixture(t, `{"cpa-a":{"base_url":"http://127.0.0.1:8317","keys":{"key-1":{"api_key":"sk-1"}}}}`,
		`{"jp":{"base_url":"http://127.0.0.1:8317","management_key":"mk-1"}}`, "")
	first := f.Clock.Now()
	w := exhaustedWindow()
	w.Source = "passive"
	a := cpaAccount{AuthIndex: "a", quotaObservedAt: first.Format(time.RFC3339), Windows: []cpaQuotaWindow{w}}
	b := cpaAccount{AuthIndex: "b"}
	f.Guard.ApplyReport(instanceReport(true, a, b))
	if f.Store.IsFrozen("cpa-a", "key-1") {
		t.Fatal("只确认一个账号受限时不应冻结实例")
	}
	f.Clock.Advance(time.Minute)
	b.quotaObservedAt, b.Windows = f.Clock.Now().Format(time.RFC3339), []cpaQuotaWindow{w}
	f.Guard.ApplyReport(instanceReport(true, a, b))
	if freeze, ok := f.Store.Get("cpa-a", "key-1"); !ok || !freeze.ExpiresAt.Equal(first.Add(quotaFreezeFallbackTTL)) {
		t.Fatalf("后一个账号耗尽时应复用前一个账号仍生效的限制，不应顺延：%+v", freeze)
	}
}

func quotaRecheckFixture(t *testing.T, file map[string]any) (*quotaGuardFixture, *resetCreditStub, *atomic.Int32) {
	t.Helper()
	stub, server := newResetCreditStub(t, []map[string]any{file})
	clears := &atomic.Int32{}
	server.Config.Handler.(*http.ServeMux).HandleFunc("POST /v8/management/routing/cooldown/reset", func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]string
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || payload["auth_index"] != "1" || len(payload) != 1 {
			t.Errorf("清除对象必须是本次复查的账号：%v", payload)
		}
		clears.Add(1)
		stubJSON(t, w, http.StatusOK, map[string]string{"status": "ok", "auth_index": "1"})
	})
	f := newQuotaGuardFixture(t, `{"cpa-a":{"base_url":"`+server.URL+`","keys":{"key-1":{"api_key":"sk-1"}}}}`,
		`{"jp":{"base_url":"`+server.URL+`","management_key":"mk-1"}}`, "")
	r := instanceReport(true, cpaAccount{AuthIndex: "1", Windows: []cpaQuotaWindow{quotaWindow("7d", "周", 0, "", "2027-01-15T08:00:00Z")}})
	r.Instances[0].BaseURL = server.URL
	f.Guard.ApplyReport(r)
	if !f.Store.IsFrozen("cpa-a", "key-1") {
		t.Fatal("初始周额度耗尽应冻结关联 Key")
	}
	f.Clock.Advance(time.Second)
	return f, stub, clears
}

const quotaOnlyCooldown = `[{"scope":"credential","reason":"credential_quota","retry_at":"2027-01-15T08:00:00Z","http_status":429}]`

func TestUseResetCreditRechecksOnlyConfirmedReset(t *testing.T) {
	for _, outcome := range []string{"reset", "nothing_to_reset", "already_redeemed"} {
		t.Run(outcome, func(t *testing.T) {
			f, stub, clears := quotaRecheckFixture(t, map[string]any{
				"auth_index": "1", "name": "codex.json", "provider": "codex", "status": "active",
				"id_token": map[string]any{"chatgpt_account_id": "acc-1"}, "cooldowns": json.RawMessage(quotaOnlyCooldown),
			})
			stub.add("GET", cpaCodexResetCreditsURL, 200, `{"available_count":1,"credits":[{"id":"c","reset_type":"codex_rate_limits","status":"available","expires_at":"2030-01-01T00:00:00Z"}]}`)
			stub.add("POST", cpaCodexResetCreditsURL+"/consume", 200, `{"outcome":"`+outcome+`"}`)
			stub.add("GET", cpaCodexUsageURL, 200, `{"rate_limit":{"allowed":true,"primary_window":{"used_percent":35,"limit_window_seconds":18000},"secondary_window":{"used_percent":23,"limit_window_seconds":604800,"reset_at":1800000000}}}`)
			resp := callCPA(t, f.Server, http.MethodPost, "/api/cpa-reset-credits/use", `{"instance":"jp","auth_index":"1"}`)
			var result cpaResetCreditUseResult
			if resp.Code != 200 || json.Unmarshal(resp.Body.Bytes(), &result) != nil || result.Outcome != outcome {
				t.Fatalf("消费结果异常：%d %s", resp.Code, resp.Body.String())
			}
			if outcome != "reset" {
				if result.Recheck != nil || clears.Load() != 0 || !f.Store.IsFrozen("cpa-a", "key-1") || len(stub.calls) != 2 {
					t.Fatal("未重置时不应发起复查或解除限制")
				}
				return
			}
			check := result.Recheck
			if check == nil || check.Quota != "available" || check.Routing != "cleared" || check.Released != 1 || clears.Load() != 1 || f.Store.IsFrozen("cpa-a", "key-1") {
				t.Fatalf("用卡后应按新用量解除两层限制：%+v", check)
			}
			if call := stub.lastCall(t); len(stub.calls) != 3 || call.Method != "GET" || call.URL != cpaCodexUsageURL || call.Header["chatgpt-account-id"] != "acc-1" {
				t.Fatalf("消费一次后应仅代查本账号用量：%+v", call)
			}
		})
	}
}

func TestQuotaRecheckSeparatesUsageFromRouting(t *testing.T) {
	const healthy = `{"five_hour":{"utilization":0},"seven_day":{"utilization":30,"resets_at":"2027-01-15T08:00:00Z"}}`
	for _, tc := range []struct {
		name, usage, cooldowns, quota, routing string
	}{
		{"短期已重置周额度仍耗尽", `{"five_hour":{"utilization":0},"seven_day":{"utilization":100}}`, quotaOnlyCooldown, "limited", "unknown"},
		{"缺少周额度", `{"five_hour":{"utilization":0}}`, quotaOnlyCooldown, "unknown", "unknown"},
		{"普通限流不能当作额度耗尽", healthy, `[{"scope":"credential","reason":"quota","retry_at":"2027-01-15T08:00:00Z","http_status":429}]`, "available", "manual"},
		{"混合冷却不清除", healthy, `[{"scope":"credential","reason":"credential_quota","retry_at":"2027-01-15T08:00:00Z"},{"scope":"model","reason":"transient_rate_limit","http_status":503}]`, "available", "manual"},
		{"旧版没有冷却明细", healthy, `null`, "available", "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, stub, clears := quotaRecheckFixture(t, map[string]any{"auth_index": "1", "name": "a.json", "provider": "claude", "cooldowns": json.RawMessage(tc.cooldowns)})
			stub.add("GET", cpaClaudeOAuthUsageURL, 200, tc.usage)
			resp := callCPA(t, f.Server, http.MethodPost, "/api/cpa-instances/jp/accounts/quota-recheck", `{"auth_index":"1"}`)
			var check cpaQuotaRecheck
			if resp.Code != 200 || json.Unmarshal(resp.Body.Bytes(), &check) != nil || check.Quota != tc.quota || check.Routing != tc.routing {
				t.Fatalf("复查结果异常：%d %s", resp.Code, resp.Body.String())
			}
			if clears.Load() != 0 || f.Store.IsFrozen("cpa-a", "key-1") != (tc.quota != "available") {
				t.Fatal("未独立处理 AMKR 额度与 CPA 冷却")
			}
		})
	}
}

func TestQuotaPatrolRechecksFrozenAccountButGETDoesNotWrite(t *testing.T) {
	f, stub, clears := quotaRecheckFixture(t, map[string]any{
		"auth_index": "1", "name": "claude.json", "provider": "claude", "cooldowns": json.RawMessage(quotaOnlyCooldown),
		"quota": map[string]any{"signals": map[string]any{"Anthropic-Ratelimit-Unified-7d-Utilization": "1", "Anthropic-Ratelimit-Unified-7d-Reset": "1800000000"}},
	})
	stub.add("GET", cpaClaudeOAuthUsageURL, 200, `{"five_hour":{"utilization":42},"seven_day":{"utilization":0}}`)
	listGuardedAccounts(t, f)
	if len(stub.calls) != 0 || clears.Load() != 0 || !f.Store.IsFrozen("cpa-a", "key-1") {
		t.Fatal("账号列表 GET 不应代查官方用量、解除原冻结或写 CPA")
	}
	f.Guard.Evaluate(t.Context())
	if clears.Load() != 1 || f.Store.IsFrozen("cpa-a", "key-1") {
		t.Fatal("应由后台巡检发现站外重置并解除两层限制")
	}
	at := f.Clock.Now()
	f.Clock.Advance(time.Second)
	view := listGuardedAccounts(t, f).Instances[0]
	a := view.Accounts[0]
	if f.Store.IsFrozen("cpa-a", "key-1") || a.QuotaExhausted || view.AllAccountsExhausted || len(a.Windows) != 2 ||
		a.Windows[0].Remaining != 0.58 || a.Windows[0].ObservedAt != at.Format(time.RFC3339Nano) || a.Windows[1].WindowMinutes != 10080 ||
		len(stub.calls) != 1 || clears.Load() != 1 {
		t.Fatalf("列表应展示已确认的现场读数及其真实时间，不应重新发起操作：%+v", a.Windows)
	}
	stub.files[0]["quota"] = map[string]any{"observed_at": f.Clock.Now().Format(time.RFC3339Nano), "signals": map[string]any{
		"Anthropic-Ratelimit-Unified-7d-Utilization": "1", "Anthropic-Ratelimit-Unified-7d-Reset": "1800000000",
	}}
	if next := listGuardedAccounts(t, f).Instances[0]; !next.AllAccountsExhausted || !f.Store.IsFrozen("cpa-a", "key-1") {
		t.Fatal("更晚的耗尽信号必须取代展示快照并重新冻结")
	}
}

func TestQuotaPatrolSlowAccountDoesNotBlockRecoveredPeer(t *testing.T) {
	peerChecked := make(chan struct{})
	var cleared atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v8/management/credentials", func(w http.ResponseWriter, r *http.Request) {
		stubJSON(t, w, 200, map[string]any{"files": []map[string]any{
			{"auth_index": "a", "provider": "claude", "cooldowns": json.RawMessage(quotaOnlyCooldown)},
			{"auth_index": "b", "provider": "claude", "cooldowns": json.RawMessage(quotaOnlyCooldown)},
		}})
	})
	mux.HandleFunc("POST /v8/management/requests/api-call", func(w http.ResponseWriter, r *http.Request) {
		var call resetCreditCall
		if err := json.NewDecoder(r.Body).Decode(&call); err != nil {
			t.Error(err)
			return
		}
		if call.AuthIndex == "a" {
			select {
			case <-peerChecked:
			case <-r.Context().Done():
				t.Error("尾部账号未能独立完成查询")
			}
			w.WriteHeader(503)
			return
		}
		close(peerChecked)
		stubJSON(t, w, 200, map[string]any{"status_code": 200, "body": `{"five_hour":{"utilization":12},"seven_day":{"utilization":18}}`})
	})
	mux.HandleFunc("POST /v8/management/routing/cooldown/reset", func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]string
		if json.NewDecoder(r.Body).Decode(&payload) != nil || payload["auth_index"] != "b" {
			t.Errorf("只能解除已恢复的 b：%v", payload)
		}
		cleared.Add(1)
		stubJSON(t, w, 200, map[string]string{"status": "ok", "auth_index": "b"})
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	f := newQuotaGuardFixture(t, `{"cpa-a":{"base_url":"`+server.URL+`","keys":{"key-1":{"api_key":"sk-1"}}}}`,
		`{"jp":{"base_url":"`+server.URL+`","management_key":"mk-1"}}`, "")
	r := instanceReport(true, cpaAccount{AuthIndex: "a", Windows: []cpaQuotaWindow{exhaustedWindow()}}, cpaAccount{AuthIndex: "b", Windows: []cpaQuotaWindow{exhaustedWindow()}})
	r.Instances[0].BaseURL = server.URL
	f.Guard.ApplyReport(r)
	f.Clock.Advance(time.Second)
	if result := f.Guard.Evaluate(t.Context()); result.Changed != 1 || cleared.Load() != 1 || f.Store.IsFrozen("cpa-a", "key-1") {
		t.Fatalf("一个账号不可读不能阻止另一个可用账号恢复选路：%+v", result)
	}
}

func TestResetCreditRechecksUnconfirmedClearWithoutConsumingAgain(t *testing.T) {
	stub, server := newResetCreditStub(t, []map[string]any{{
		"auth_index": "1", "name": "codex.json", "provider": "codex", "cooldowns": json.RawMessage(quotaOnlyCooldown),
		"id_token": map[string]any{"chatgpt_account_id": "acc-1"},
	}})
	stub.add("GET", cpaCodexResetCreditsURL, 200, `{"available_count":1,"credits":[{"id":"c","reset_type":"codex_rate_limits","status":"available","expires_at":"2030-01-01T00:00:00Z"}]}`)
	stub.add("POST", cpaCodexResetCreditsURL+"/consume", 200, `{"outcome":"reset"}`)
	stub.add("GET", cpaCodexUsageURL, 200, `{"rate_limit":{"primary_window":{"used_percent":2,"limit_window_seconds":18000},"secondary_window":{"used_percent":15,"limit_window_seconds":604800}}}`)
	var clears atomic.Int32
	server.Config.Handler.(*http.ServeMux).HandleFunc("POST /v8/management/routing/cooldown/reset", func(w http.ResponseWriter, r *http.Request) {
		clears.Add(1)
		w.WriteHeader(502)
	})
	f := newQuotaGuardFixture(t, `{}`, `{"jp":{"base_url":"`+server.URL+`","management_key":"mk-1"}}`, "")
	// 接管定时投递，模拟第一次清除已在上游生效、但响应丢失。
	f.Guard.rechecks = make(chan cpaRecheckTarget, 1)
	resp := callCPA(t, f.Server, http.MethodPost, "/api/cpa-reset-credits/use", `{"instance":"jp","auth_index":"1"}`)
	var result cpaResetCreditUseResult
	if json.Unmarshal(resp.Body.Bytes(), &result) != nil || result.Outcome != "reset" || result.Recheck == nil ||
		result.Recheck.Routing != "failed" || !result.Recheck.Retrying || len(f.Guard.rechecks) != 1 {
		t.Fatalf("应保留用卡成功结果并复核冷却：%s", resp.Body.String())
	}
	stub.files[0]["cooldowns"] = json.RawMessage(`[]`)
	target := <-f.Guard.rechecks
	target.start = time.Now().Add(-time.Minute)
	f.Guard.retryCPAQuota(t.Context(), target)
	if clears.Load() != 1 || len(stub.calls) != 4 || stub.lastCall(t).URL != cpaCodexUsageURL {
		t.Fatal("复查应重新确认额度和冷却，不得重复消费或重放已生效的清除操作")
	}
}
