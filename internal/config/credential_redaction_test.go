package config

import (
	"strings"
	"testing"
)

// TestCredentialRedactionDefaults 钉住「旧配置不写该段」时的默认策略：关闭、mask、
// 全部内置类别，且没有任何例外与可信目标。
func TestCredentialRedactionDefaults(t *testing.T) {
	cfg, err := ParseCredentialRedactionConfig(nil)
	if err != nil {
		t.Fatalf("缺失 credential_redaction 不应报错: %v", err)
	}
	if cfg.Enabled || cfg.Action != RedactionActionMask {
		t.Fatalf("默认策略应为关闭 + mask: %+v", cfg)
	}
	if strings.Join(cfg.Categories, ",") != strings.Join(RedactionBuiltinCategories, ",") {
		t.Fatalf("默认类别应为全部内置类别: %v", cfg.Categories)
	}
	if len(cfg.Rules) != 0 || len(cfg.Exceptions) != 0 || len(cfg.TrustedProviders) != 0 || cfg.TrustedModel != "" {
		t.Fatalf("默认策略不应带规则、例外与可信目标: %+v", cfg)
	}
	if got := cfg.ActionFor("any"); got != RedactionActionMask {
		t.Fatalf("未配置覆盖时 ActionFor = %q，期望 mask", got)
	}
}

// TestCredentialRedactionParseAndActionFor 覆盖全量字段的解析与按空间覆盖动作。
func TestCredentialRedactionParseAndActionFor(t *testing.T) {
	cfg, err := ParseCredentialRedactionConfig(canonicalMust(t, `{
		"enabled": true,
		"action": "warn",
		"categories": ["managed", "token", "managed"],
		"rules": [{"name": "内部工单号", "pattern": "TICKET-[0-9]{4}"}],
		"exceptions": ["sk-public-demo"],
		"trusted_providers": ["p1"],
		"trusted_model": "m1",
		"workspaces": {"ws-a": {"action": "block"}, "ws-b": {"action": "route"}}
	}`))
	if err != nil {
		t.Fatalf("全量策略解析失败: %v", err)
	}
	if !cfg.Enabled || cfg.Action != RedactionActionWarn {
		t.Fatalf("开关与动作解析错误: %+v", cfg)
	}
	if strings.Join(cfg.Categories, ",") != "managed,token" {
		t.Fatalf("类别应去重并保留顺序: %v", cfg.Categories)
	}
	if len(cfg.Rules) != 1 || cfg.Rules[0].Name != "内部工单号" || cfg.Rules[0].Pattern != "TICKET-[0-9]{4}" {
		t.Fatalf("自定义规则解析错误: %+v", cfg.Rules)
	}
	if len(cfg.Exceptions) != 1 || cfg.Exceptions[0] != "sk-public-demo" {
		t.Fatalf("例外解析错误: %+v", cfg.Exceptions)
	}
	if len(cfg.TrustedProviders) != 1 || cfg.TrustedProviders[0] != "p1" || cfg.TrustedModel != "m1" {
		t.Fatalf("可信目标解析错误: %+v / %q", cfg.TrustedProviders, cfg.TrustedModel)
	}
	for workspace, want := range map[string]string{
		"ws-a": RedactionActionBlock,
		"ws-b": RedactionActionRoute,
		"ws-c": RedactionActionWarn,
		"":     RedactionActionWarn,
	} {
		if got := cfg.ActionFor(workspace); got != want {
			t.Errorf("ActionFor(%q) = %q，期望 %q", workspace, got, want)
		}
	}

	// 规范化对象必须能原样再解析一次（设置回显 -> 保存的往返）。
	again, err := ParseCredentialRedactionConfig(cfg.Value())
	if err != nil {
		t.Fatalf("规范化对象应能再次解析: %v", err)
	}
	if again.Action != cfg.Action || len(again.Rules) != 1 || again.ActionFor("ws-b") != RedactionActionRoute ||
		len(again.Exceptions) != 1 || again.Exceptions[0] != "sk-public-demo" {
		t.Fatalf("往返后策略不一致: %+v", again)
	}
}

// TestCredentialRedactionRejectsInvalid 钉住健全性校验：非法动作、未知字段、空匹配、
// route 缺可信目标、数量上限，以及「敏感原值不进错误文本」。
func TestCredentialRedactionRejectsInvalid(t *testing.T) {
	const secret = "sk-live-do-not-echo"
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"非法动作", `{"action": "delete"}`, "mask / warn / block / route"},
		{"动作类型错", `{"action": 1}`, "mask / warn / block / route"},
		{"未知字段", `{"unknown": true}`, "不支持字段"},
		{"不是对象", `[]`, "必须是对象"},
		{"空类别", `{"categories": []}`, "至少要保留一个内置类别"},
		{"非内置类别", `{"categories": ["api_key", "custom"]}`, "只支持内置类别"},
		{"非法正则", `{"rules": [{"name": "r", "pattern": "("}]}`, "不是合法的 Go RE2 正则"},
		{"空匹配正则", `{"rules": [{"name": "r", "pattern": "a*"}]}`, "不能匹配空字符串"},
		{"规则缺名字", `{"rules": [{"pattern": "x+"}]}`, "rules[0].name 必须是字符串"},
		{"规则重名", `{"rules": [{"name": "r", "pattern": "x+"}, {"name": "r", "pattern": "y+"}]}`, "重复"},
		{"例外非字符串", `{"exceptions": [{"value":"` + secret + `"}]}`, "exceptions[0] 必须是字符串"},
		{"例外为空", `{"exceptions": [""]}`, "exceptions[0] 不能为空"},
		{"空间动作非法", `{"workspaces": {"ws": {"action": "nope"}}}`, "mask / warn / block / route"},
		{"全局 route 缺可信目标", `{"action": "route"}`, "trusted_providers 与 trusted_model"},
		{"空间 route 缺可信目标", `{"workspaces": {"ws": {"action": "route"}}}`, "trusted_providers 与 trusted_model"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseCredentialRedactionConfig(canonicalMust(t, tc.raw))
			if err == nil {
				t.Fatalf("非法策略必须被拒绝: %s", tc.raw)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("错误文本 = %q，期望包含 %q", err.Error(), tc.want)
			}
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("错误文本泄露了例外原值: %q", err.Error())
			}
		})
	}

	// 数量上限：超过 MaxRedactionRules 条必须被拒绝。
	var many strings.Builder
	many.WriteString(`{"rules": [`)
	for i := 0; i <= MaxRedactionRules; i++ {
		if i > 0 {
			many.WriteString(",")
		}
		many.WriteString(`{"name": "r`)
		many.WriteString(strings.Repeat("x", i))
		many.WriteString(`", "pattern": "a+"}`)
	}
	many.WriteString(`]}`)
	if _, err := ParseCredentialRedactionConfig(canonicalMust(t, many.String())); err == nil ||
		!strings.Contains(err.Error(), "最多") {
		t.Fatalf("规则数量超限必须被拒绝: %v", err)
	}
}

// TestCredentialRedactionLegacyRestoreIgnored 钉住旧还原字段的兼容边界：旧 restore 布尔
// 与未发布的 restore_mode 三个取值只被接受和校验，不再进入策略快照，也不再回显。
func TestCredentialRedactionLegacyRestoreIgnored(t *testing.T) {
	for _, raw := range []string{
		`{}`,
		`{"restore": false}`,
		`{"restore": true}`,
		`{"restore_mode": "off"}`,
		`{"restore_mode": "text"}`,
		`{"restore_mode": "full"}`,
		`{"restore": true, "restore_mode": "full"}`,
	} {
		cfg, err := ParseCredentialRedactionConfig(canonicalMust(t, raw))
		if err != nil {
			t.Fatalf("旧还原字段不应被拒绝: %s: %v", raw, err)
		}
		value := cfg.Value()
		for _, key := range []string{"restore", "restore_mode"} {
			if _, ok := value.LookupOK(key); ok {
				t.Fatalf("回显不应再带 %s: %s", key, raw)
			}
		}
		if _, err := ParseCredentialRedactionConfig(value); err != nil {
			t.Fatalf("回显应能再次解析: %v", err)
		}
	}

	// 类型与取值仍然校验：写错就拒绝，不能悄悄放过。
	for _, raw := range []string{
		`{"restore": "yes"}`,
		`{"restore_mode": "all"}`,
		`{"restore_mode": ""}`,
		`{"restore_mode": 1}`,
		`{"restore": true, "restore_mode": "partial"}`,
	} {
		if _, err := ParseCredentialRedactionConfig(canonicalMust(t, raw)); err == nil {
			t.Errorf("非法策略必须被拒绝: %s", raw)
		}
	}
}

// TestCredentialRedactionInRouterConfig 确认 FromDict 会把该段读进 RouterConfig，
// 坏策略会让整份配置加载失败。
func TestCredentialRedactionInRouterConfig(t *testing.T) {
	raw := canonicalMust(t, `{
		"config_version": 4,
		"local_api_key": "k",
		"credential_redaction": {"enabled": true, "action": "block", "categories": ["managed"]},
		"providers": {"p1": {"base_url": "https://p1.example.test", "keys": {"k1": {"api_key": "sk1"}}}},
		"models": {"m1": {"targets": [{"provider": "p1", "key": "k1", "upstream_model": "up1"}]}}
	}`)
	cfg, err := FromDict(raw)
	if err != nil {
		t.Fatalf("带 credential_redaction 的配置应能加载: %v", err)
	}
	if !cfg.CredentialRedaction.Enabled || cfg.CredentialRedaction.Action != RedactionActionBlock ||
		len(cfg.CredentialRedaction.Categories) != 1 {
		t.Fatalf("RouterConfig.CredentialRedaction 解析错误: %+v", cfg.CredentialRedaction)
	}

	raw.SetKey("credential_redaction", canonicalMust(t, `{"action": "route"}`))
	if _, err := FromDict(raw); err == nil {
		t.Fatal("route 缺可信目标时整份配置必须加载失败")
	}
}
