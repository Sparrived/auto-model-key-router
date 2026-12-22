package api

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Sparrived/auto-model-key-router/internal/quota"
)

func TestAccountsProviderKeys(t *testing.T) {
	requests := stubSubscriptions(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusUnauthorized) })
	fixture := newQuotaGuardFixture(t, `{
		"plain":{"base_url":"https://private.invalid","keys":{"shared":{"api_key":"private-secret"},"off":{"api_key":"private-secret","enabled":false}}},
		"sub":{"base_url":"https://opencode.ai/zen/go/v1","keys":{"shared":{"api_key":"sk-sub"},"paused":{"api_key":"sk-pause","enabled":false}}},
		"linked":{"base_url":"http://127.0.0.1:8337/","keys":{"shared":{"api_key":"sk-linked"},"disabled":{"api_key":"sk-linked-off","enabled":false}}}
	}`, `{"broken":{"base_url":"http://127.0.0.1:8337"}}`, `"models":{
		"z":{"targets":[{"provider":"sub","key":"shared"},{"provider":"plain","key":"shared","name":"alias"},{"provider":"plain","key":"shared","upstream_model":"another"}]},
		"a":{"targets":[{"provider":"plain","key":"shared","enabled":false}]}
	},`)
	fixture.Server.QuotaGuard = nil
	if _, err := fixture.Store.Upsert(quota.Freeze{ProviderID: "plain", KeyName: "shared", Scope: "upstream", ExpiresAt: fixture.Clock.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	revision := decodeCPAInstances(t, callCPA(t, fixture.Server, "GET", "/api/cpa-instances", "")).ConfigRevision
	w := callCPA(t, fixture.Server, "GET", "/api/cpa-accounts", "")
	var result cpaAccountsResponse
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || revision == "" || result.ConfigRevision != revision {
		t.Fatal("清单版本不一致或请求失败", w.Code)
	}
	if strings.Contains(w.Body.String(), "private-secret") || strings.Contains(w.Body.String(), "private.invalid") {
		t.Fatal("普通供应商的密钥或地址不应输出")
	}
	if requests.count() != 1 || len(result.Subscriptions) != 1 || result.Subscriptions[0].OK || len(result.Instances) != 1 || result.Instances[0].OK {
		t.Fatal("失败的订阅或实例应保留原有卡片，无额外采集")
	}
	rows := result.ProviderKeys
	if len(rows) != 3 || rows[0].ProviderID != "plain" || rows[0].KeyName != "shared" || !rows[0].Enabled || !slices.Equal(rows[0].Models, []string{"a", "z"}) || rows[0].Freeze == nil || rows[0].Freeze.Scope != "upstream" {
		t.Fatalf("Key 坐标、模型绑定或冻结归属不正确：%+v", rows)
	}
	if rows[1].KeyName != "off" || rows[2].ProviderID != "sub" || rows[2].KeyName != "paused" {
		t.Fatalf("未展示的停用 Key 不应丢失：%+v", rows)
	}
	for _, row := range rows[1:] {
		if row.Enabled || row.Models == nil || len(row.Models) != 0 || row.Freeze != nil {
			t.Fatalf("停用 Key 元数据异常：%+v", row)
		}
	}
}
