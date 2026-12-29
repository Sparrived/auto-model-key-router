package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/Sparrived/auto-model-key-router/internal/config"
)

func TestCredentialRedactionSettingsAndPreview(t *testing.T) {
	s, path := newOpsTestServer(t, nil)
	const preview = "/api/settings/credential-redaction/preview"
	const policy = `{"enabled":true,"action":"mask","workspaces":{"ops":{"action":"block"}},"rules":[{"name":"工号","pattern":"EMP-[0-9]+"}]}`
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
			} `json:"credential_redaction"`
		} `json:"settings"`
	}
	if json.Unmarshal(get.Body.Bytes(), &response) != nil || response.Revision == "" || response.Settings.Policy.Enabled || response.Settings.Policy.Action != "mask" ||
		strings.Contains(get.Body.String(), `"restore"`) {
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
	if put.Code != 200 || json.Unmarshal(put.Body.Bytes(), &response) != nil || !response.Settings.Policy.Enabled || response.Settings.Policy.Action != "mask" ||
		strings.Contains(put.Body.String(), `"restore"`) {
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

// TestCredentialRedactionLegacyRestoreSettings 钉住管理接口对旧还原字段的兼容：写入照旧
// 接受并校验，读取与写入的回显都不再输出还原字段，预览只遮蔽、不回填配置。
func TestCredentialRedactionLegacyRestoreSettings(t *testing.T) {
	s, path := newOpsTestServer(t, nil)
	var response struct {
		Revision string `json:"config_revision"`
		Settings struct {
			Policy struct {
				Enabled bool
				Action  string
			} `json:"credential_redaction"`
		} `json:"settings"`
	}
	hasRestore := func(body string) bool {
		return strings.Contains(body, `"restore"`) || strings.Contains(body, `"restore_mode"`)
	}
	load := func() string {
		get := opsRequest(t, s, http.MethodGet, "/api/settings", nil, "full")
		if get.Code != 200 || json.Unmarshal(get.Body.Bytes(), &response) != nil {
			t.Fatalf("读取设置失败：%d %s", get.Code, get.Body.String())
		}
		return get.Body.String()
	}
	if body := load(); hasRestore(body) {
		t.Fatalf("读取不应回显还原字段：%s", body)
	}

	// 预览带旧 restore_mode 只是草稿：只遮蔽，不回填配置。
	sample := `{"workspace":"","text":"EMP-123456","credential_redaction":{"enabled":true,"action":"mask","restore_mode":"full","rules":[{"name":"工号","pattern":"EMP-[0-9]+"}]}}`
	preview := opsRequest(t, s, http.MethodPost, "/api/settings/credential-redaction/preview", []byte(sample), "full")
	if preview.Code != 200 || strings.Contains(preview.Body.String(), "EMP-123456") {
		t.Fatalf("预览结果错误：%d %s", preview.Code, preview.Body.String())
	}
	revision := response.Revision
	if body := load(); response.Revision != revision || hasRestore(body) {
		t.Fatalf("预览不得回填配置：%s", body)
	}

	// 保存带旧还原字段的策略：写入被接受，回显不再带这些字段。
	update := fmt.Sprintf(`{"config_revision":%q,"credential_redaction":{"enabled":true,"action":"mask","restore":true,"restore_mode":"full"}}`, revision)
	put := opsRequest(t, s, http.MethodPut, "/api/settings", []byte(update), "full")
	if put.Code != 200 || json.Unmarshal(put.Body.Bytes(), &response) != nil || !response.Settings.Policy.Enabled || response.Settings.Policy.Action != "mask" || hasRestore(put.Body.String()) {
		t.Fatalf("保存旧还原字段失败：%d %s", put.Code, put.Body.String())
	}
	if cfg, err := config.Load(path); err != nil || !cfg.CredentialRedaction.Enabled || cfg.CredentialRedaction.Action != "mask" {
		t.Fatalf("策略未落盘：%v", err)
	}

	// 非法模式被拒，且不得落盘。
	bad := opsRequest(t, s, http.MethodPut, "/api/settings",
		[]byte(fmt.Sprintf(`{"config_revision":%q,"credential_redaction":{"restore_mode":"all"}}`, response.Revision)), "full")
	if bad.Code != 422 {
		t.Fatalf("非法模式应被拒绝：%d %s", bad.Code, bad.Body.String())
	}
	if again, err := config.Load(path); err != nil || !again.CredentialRedaction.Enabled || again.CredentialRedaction.Action != "mask" {
		t.Fatalf("非法模式不得落盘：%v", err)
	}

	// 落盘的策略同样不带旧还原字段：旧配置不会被管理写入继续污染。
	if saved, err := os.ReadFile(path); err != nil || hasRestore(string(saved)) {
		t.Fatalf("落盘配置不应带还原字段：%v %s", err, saved)
	}
}
