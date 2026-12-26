package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/Sparrived/auto-model-key-router/internal/config"
)

func TestCredentialRedactionSettingsAndPreview(t *testing.T) {
	s, path := newOpsTestServer(t, nil)
	const preview = "/api/settings/credential-redaction/preview"
	const policy = `{"enabled":true,"action":"mask","restore":true,"workspaces":{"ops":{"action":"block"}},"rules":[{"name":"工号","pattern":"EMP-[0-9]+"}]}`
	const sample = `{"workspace":"ops","text":"EMP-123456","credential_redaction":` + policy + `}`
	if denied := opsRequest(t, s, http.MethodPost, preview, []byte(sample), "invalid"); denied.Code != 401 {
		t.Fatalf("未授权预览：%d", denied.Code)
	}
	get := opsRequest(t, s, http.MethodGet, "/api/settings", nil, "full")
	var response struct {
		Revision string `json:"config_revision"`
		Settings struct {
			Policy struct {
				Enabled bool
				Action  string
				Restore bool
			} `json:"credential_redaction"`
		} `json:"settings"`
	}
	if json.Unmarshal(get.Body.Bytes(), &response) != nil || response.Revision == "" || response.Settings.Policy.Enabled || response.Settings.Policy.Action != "mask" {
		t.Fatalf("旧配置默认值错误：%s", get.Body.String())
	}
	result := opsRequest(t, s, http.MethodPost, preview, []byte(sample), "full")
	var p struct {
		Text   string
		Action string
		Counts map[string]int
	}
	if result.Code != 200 || result.Header().Get("Cache-Control") != "no-store" || json.Unmarshal(result.Body.Bytes(), &p) != nil || p.Action != "block" || p.Counts["custom"] != 1 || !strings.HasPrefix(p.Text, "{{AMKR_") || strings.Contains(result.Body.String(), "EMP-123456") {
		t.Fatalf("预览结果错误：%d %s", result.Code, result.Body.String())
	}
	// 预览不能污染配置版本；提交仍应使用预览前的版本。
	update := fmt.Sprintf(`{"config_revision":%q,"credential_redaction":%s}`, response.Revision, policy)
	put := opsRequest(t, s, http.MethodPut, "/api/settings", []byte(update), "full")
	if put.Code != 200 || json.Unmarshal(put.Body.Bytes(), &response) != nil || !response.Settings.Policy.Enabled || !response.Settings.Policy.Restore {
		t.Fatalf("策略更新失败：%d %s", put.Code, put.Body.String())
	}
	cfg, err := config.Load(path)
	if err != nil || cfg.CredentialRedaction.ActionFor("ops") != "block" || len(cfg.CredentialRedaction.Rules) != 1 {
		t.Fatalf("设置未落盘：%v", err)
	}
	if bad := opsRequest(t, s, http.MethodPost, preview, []byte(strings.Replace(sample, "EMP-[0-9]+", "invalid[", 1)), "full"); bad.Code != 422 || strings.Contains(bad.Body.String(), "invalid[") || strings.Contains(bad.Body.String(), "EMP-123456") {
		t.Fatalf("错误应拒绝且不回显：%s", bad.Body.String())
	}
}
