package config

import (
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/Sparrived/auto-model-key-router/internal/canonical"
)

// 本文件是凭据脱敏策略（配置里的 credential_redaction 段）的解析与规范化。
//
// 策略只回答「检测哪些类别、命中后怎么办」；真正的检测与替换在 internal/redact。
// 这里负责三件事：默认值、类型校验、健全性上限。上限是为了让配置文件与设置接口
// 不会被一份失控的策略撑爆；正则也在落盘前就编译一次，坏策略不会等到运行期才炸。
//
// 隐私约束：错误文本只带字段名与下标，**绝不回显** exceptions 等字段的内容——
// 例外项是明文凭据，进了错误文本就会随响应与日志外泄。

// 命中后的四种动作，也是全部合法取值。
const (
	RedactionActionMask  = "mask"
	RedactionActionWarn  = "warn"
	RedactionActionBlock = "block"
	RedactionActionRoute = "route"
)

// RedactionBuiltinCategories 是内置检测类别，顺序即默认顺序。
//
// categories 只控制这些内置类别；自定义规则（rules）不在其中，始终生效。
var RedactionBuiltinCategories = []string{"managed", "api_key", "token", "password", "private_key"}

// 健全性上限。数量防的是策略体积，长度防的是单条内容；两者都只挡失控输入，
// 不影响任何现实配置。
const (
	MaxRedactionRules            = 32
	MaxRedactionRuleNameLen      = 64
	MaxRedactionRulePatternLen   = 512
	MaxRedactionExceptions       = 256
	MaxRedactionExceptionLen     = 4096
	MaxRedactionTrustedProviders = 64
	MaxRedactionTrustedModelLen  = 128
	MaxRedactionWorkspaces       = 64
	MaxRedactionWorkspaceLen     = 128
)

// RedactionRule 是一条自定义规则。
//
// Name 只用于展示与计数；Pattern 是 Go RE2 正则，命中片段整体作为待脱敏的凭据。
type RedactionRule struct {
	Name    string
	Pattern string
}

// RedactionWorkspace 是按工作空间覆盖的动作。
type RedactionWorkspace struct {
	Action string
}

// CredentialRedactionConfig 是凭据脱敏策略快照。
type CredentialRedactionConfig struct {
	Enabled          bool
	Action           string
	Categories       []string
	Rules            []RedactionRule
	Exceptions       []string
	TrustedProviders []string
	TrustedModel     string
	Workspaces       map[string]RedactionWorkspace
}

// ActionFor 返回某个工作空间真正生效的动作：配了覆盖用覆盖，否则用全局动作。
//
// 它不看 Enabled——开关由调用方（internal/redact 与代理）判定，这里只回答
// 「命中后怎么办」。
func (c CredentialRedactionConfig) ActionFor(workspace string) string {
	if workspace != "" {
		if override, ok := c.Workspaces[workspace]; ok && override.Action != "" {
			return override.Action
		}
	}
	return c.Action
}

// ParseCredentialRedactionConfig 严格读取可选设置。旧配置不需要补写该字段，
// 缺失时得到默认策略（关闭、mask、全部内置类别）。
func ParseCredentialRedactionConfig(raw *canonical.Value) (CredentialRedactionConfig, error) {
	cfg := CredentialRedactionConfig{
		Action:     RedactionActionMask,
		Categories: append([]string(nil), RedactionBuiltinCategories...),
		Workspaces: map[string]RedactionWorkspace{},
	}
	if raw == nil || raw.IsNull() {
		return cfg, nil
	}
	if !raw.IsObject() {
		return CredentialRedactionConfig{}, errf("credential_redaction 必须是对象")
	}
	for _, key := range raw.Obj.Keys() {
		value := raw.Lookup(key)
		var err error
		switch key {
		case "enabled":
			cfg.Enabled, err = redactionBool(value, "enabled")
		case "action":
			cfg.Action, err = redactionAction(value, "action")
		// 旧的还原开关只为兼容保留：照旧校验类型与取值，但结果不再进入策略快照——
		// 还原已统一为脱敏命中后自动进行，策略不再需要、也不再回显还原档位。
		case "restore":
			_, err = redactionBool(value, "restore")
		case "restore_mode":
			err = redactionLegacyRestoreMode(value)
		case "categories":
			cfg.Categories, err = parseRedactionCategories(value)
		case "rules":
			cfg.Rules, err = parseRedactionRules(value)
		case "exceptions":
			cfg.Exceptions, err = parseRedactionStrings(value, "exceptions", MaxRedactionExceptions, MaxRedactionExceptionLen)
		case "trusted_providers":
			cfg.TrustedProviders, err = parseRedactionStrings(value, "trusted_providers", MaxRedactionTrustedProviders, MaxRedactionTrustedModelLen)
		case "trusted_model":
			cfg.TrustedModel, err = redactionString(value, "trusted_model", MaxRedactionTrustedModelLen, true)
		case "workspaces":
			cfg.Workspaces, err = parseRedactionWorkspaces(value)
		default:
			return CredentialRedactionConfig{}, errf("credential_redaction 不支持字段 %q", key)
		}
		if err != nil {
			return CredentialRedactionConfig{}, err
		}
	}
	if err := cfg.checkTrustedTarget(); err != nil {
		return CredentialRedactionConfig{}, err
	}
	return cfg, nil
}

// checkTrustedTarget 施加跨字段约束：route 表示「原文只发给显式可信的供应商」，
// 没有可信目标就没有地方可发，因此全局动作或任一空间覆盖用了 route 就必须同时
// 给出 trusted_providers 与 trusted_model。
//
// 这里只查「非空」；供应商与模型是否真的存在由运行期判定——解析阶段看不到完整
// 的供应商清单。
func (cfg CredentialRedactionConfig) checkTrustedTarget() error {
	needsTarget := cfg.Action == RedactionActionRoute
	for _, override := range cfg.Workspaces {
		if override.Action == RedactionActionRoute {
			needsTarget = true
		}
	}
	if needsTarget && (len(cfg.TrustedProviders) == 0 || cfg.TrustedModel == "") {
		return errf("credential_redaction 使用 route 动作时必须同时填写 trusted_providers 与 trusted_model")
	}
	return nil
}

// Value 返回设置回显、预览草稿与落盘共用的规范化对象（始终是全量字段）。
func (cfg CredentialRedactionConfig) Value() *canonical.Value {
	action := cfg.Action
	if action == "" {
		action = RedactionActionMask
	}
	categories := cfg.Categories
	if len(categories) == 0 {
		categories = RedactionBuiltinCategories
	}
	rules := make([]*canonical.Value, 0, len(cfg.Rules))
	for _, rule := range cfg.Rules {
		rules = append(rules, canonical.NewObjectOf(
			canonical.ObjectPair{Key: "name", Value: canonical.NewString(rule.Name)},
			canonical.ObjectPair{Key: "pattern", Value: canonical.NewString(rule.Pattern)},
		))
	}
	// 工作空间按名字排序：map 的遍历顺序不确定，而这份对象会被写进配置文件。
	workspaces := canonical.NewObject()
	names := make([]string, 0, len(cfg.Workspaces))
	for name := range cfg.Workspaces {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		workspaces.SetKey(name, canonical.NewObjectOf(
			canonical.ObjectPair{Key: "action", Value: canonical.NewString(cfg.Workspaces[name].Action)},
		))
	}
	return canonical.NewObjectOf(
		canonical.ObjectPair{Key: "enabled", Value: canonical.NewBool(cfg.Enabled)},
		canonical.ObjectPair{Key: "action", Value: canonical.NewString(action)},
		canonical.ObjectPair{Key: "categories", Value: canonical.NewStringArray(categories)},
		canonical.ObjectPair{Key: "rules", Value: canonical.NewArray(rules...)},
		canonical.ObjectPair{Key: "exceptions", Value: canonical.NewStringArray(cfg.Exceptions)},
		canonical.ObjectPair{Key: "trusted_providers", Value: canonical.NewStringArray(cfg.TrustedProviders)},
		canonical.ObjectPair{Key: "trusted_model", Value: canonical.NewString(cfg.TrustedModel)},
		canonical.ObjectPair{Key: "workspaces", Value: workspaces},
	)
}

// validRedactionAction 报告动作是否合法。
func validRedactionAction(action string) bool {
	switch action {
	case RedactionActionMask, RedactionActionWarn, RedactionActionBlock, RedactionActionRoute:
		return true
	default:
		return false
	}
}

// isRedactionBuiltinCategory 报告类别名是否是内置类别。
func isRedactionBuiltinCategory(name string) bool {
	for _, builtin := range RedactionBuiltinCategories {
		if name == builtin {
			return true
		}
	}
	return false
}

// redactionBool 读布尔字段。
func redactionBool(value *canonical.Value, path string) (bool, error) {
	parsed, ok := value.AsBool()
	if !ok {
		return false, errf("credential_redaction.%s 必须是布尔值", path)
	}
	return parsed, nil
}

// redactionAction 读动作字段；非法取值不回报原值。
func redactionAction(value *canonical.Value, path string) (string, error) {
	text, ok := value.AsString()
	if !ok || !validRedactionAction(text) {
		return "", errf("credential_redaction.%s 必须是 mask / warn / block / route 之一", path)
	}
	return text, nil
}

// redactionLegacyRestoreMode 只校验已废弃的 restore_mode 字段：三个旧取值仍然合法，
// 写错照旧拒绝（非法取值不回报原值），但合法取值不再影响策略。
func redactionLegacyRestoreMode(value *canonical.Value) error {
	text, ok := value.AsString()
	if !ok || (text != "off" && text != "text" && text != "full") {
		return errf("credential_redaction.restore_mode 必须是 off / text / full 之一")
	}
	return nil
}

// redactionString 读字符串字段并施加长度上限。
func redactionString(value *canonical.Value, path string, maxLen int, allowEmpty bool) (string, error) {
	text, ok := value.AsString()
	if !ok {
		return "", errf("credential_redaction.%s 必须是字符串", path)
	}
	if !allowEmpty && strings.TrimSpace(text) == "" {
		return "", errf("credential_redaction.%s 不能为空", path)
	}
	if utf8.RuneCountInString(text) > maxLen {
		return "", errf("credential_redaction.%s 长度不能超过 %d 个字符", path, maxLen)
	}
	return text, nil
}

// parseRedactionStrings 读字符串数组并施加数量与长度上限。
//
// 错误只带下标、不带元素内容：exceptions 里是明文凭据。
func parseRedactionStrings(value *canonical.Value, path string, maxCount, maxLen int) ([]string, error) {
	if !value.IsArray() {
		return nil, errf("credential_redaction.%s 必须是字符串数组", path)
	}
	if value.Len() > maxCount {
		return nil, errf("credential_redaction.%s 最多 %d 项", path, maxCount)
	}
	out := make([]string, 0, value.Len())
	for i, item := range value.Items() {
		text, ok := item.AsString()
		if !ok {
			return nil, errf("credential_redaction.%s[%d] 必须是字符串", path, i)
		}
		if strings.TrimSpace(text) == "" {
			return nil, errf("credential_redaction.%s[%d] 不能为空", path, i)
		}
		if utf8.RuneCountInString(text) > maxLen {
			return nil, errf("credential_redaction.%s[%d] 长度不能超过 %d 个字符", path, i, maxLen)
		}
		out = append(out, text)
	}
	return out, nil
}

// parseRedactionCategories 读内置类别清单：非空、只允许内置类别、重复项只留一个。
func parseRedactionCategories(value *canonical.Value) ([]string, error) {
	items, err := parseRedactionStrings(value, "categories", len(RedactionBuiltinCategories), MaxRedactionWorkspaceLen)
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, errf("credential_redaction.categories 至少要保留一个内置类别")
	}
	out := make([]string, 0, len(items))
	seen := make(map[string]bool, len(items))
	for _, name := range items {
		if !isRedactionBuiltinCategory(name) {
			return nil, errf("credential_redaction.categories 只支持内置类别 %s", strings.Join(RedactionBuiltinCategories, " / "))
		}
		if seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	return out, nil
}

// parseRedactionRules 读自定义规则：名字与正则都必填，正则必须是能编译的 Go RE2
// 且不能匹配空字符串（否则每个位置都是命中，替换会产出满地占位符）。
func parseRedactionRules(value *canonical.Value) ([]RedactionRule, error) {
	if !value.IsArray() {
		return nil, errf("credential_redaction.rules 必须是数组")
	}
	if value.Len() > MaxRedactionRules {
		return nil, errf("credential_redaction.rules 最多 %d 条", MaxRedactionRules)
	}
	out := make([]RedactionRule, 0, value.Len())
	names := make(map[string]bool, value.Len())
	for i, item := range value.Items() {
		if !item.IsObject() {
			return nil, errf("credential_redaction.rules[%d] 必须是对象", i)
		}
		for _, key := range item.Obj.Keys() {
			if key != "name" && key != "pattern" {
				return nil, errf("credential_redaction.rules[%d] 不支持字段 %q", i, key)
			}
		}
		name, err := redactionString(item.Lookup("name"), "rules["+strconv.Itoa(i)+"].name", MaxRedactionRuleNameLen, false)
		if err != nil {
			return nil, err
		}
		pattern, err := redactionString(item.Lookup("pattern"), "rules["+strconv.Itoa(i)+"].pattern", MaxRedactionRulePatternLen, false)
		if err != nil {
			return nil, err
		}
		compiled, err := regexp.Compile(pattern)
		if err != nil {
			// 编译错误文本会带上正则片段，因此只报位置。
			return nil, errf("credential_redaction.rules[%d].pattern 不是合法的 Go RE2 正则", i)
		}
		if compiled.MatchString("") {
			return nil, errf("credential_redaction.rules[%d].pattern 不能匹配空字符串", i)
		}
		if names[name] {
			return nil, errf("credential_redaction.rules[%d].name 与前面的规则重复", i)
		}
		names[name] = true
		out = append(out, RedactionRule{Name: name, Pattern: pattern})
	}
	return out, nil
}

// parseRedactionWorkspaces 读按空间覆盖的动作表。
func parseRedactionWorkspaces(value *canonical.Value) (map[string]RedactionWorkspace, error) {
	if !value.IsObject() {
		return nil, errf("credential_redaction.workspaces 必须是对象")
	}
	if value.Obj.Len() > MaxRedactionWorkspaces {
		return nil, errf("credential_redaction.workspaces 最多 %d 个空间", MaxRedactionWorkspaces)
	}
	out := make(map[string]RedactionWorkspace, value.Obj.Len())
	for i, name := range value.Obj.Keys() {
		if strings.TrimSpace(name) == "" || utf8.RuneCountInString(name) > MaxRedactionWorkspaceLen {
			return nil, errf("credential_redaction.workspaces 的空间名不能为空且不超过 %d 个字符", MaxRedactionWorkspaceLen)
		}
		item := value.Lookup(name)
		if !item.IsObject() {
			return nil, errf("credential_redaction.workspaces[%d] 必须是对象", i)
		}
		for _, key := range item.Obj.Keys() {
			if key != "action" {
				return nil, errf("credential_redaction.workspaces[%d] 不支持字段 %q", i, key)
			}
		}
		action, err := redactionAction(item.Lookup("action"), "workspaces["+strconv.Itoa(i)+"].action")
		if err != nil {
			return nil, err
		}
		out[name] = RedactionWorkspace{Action: action}
	}
	return out, nil
}
