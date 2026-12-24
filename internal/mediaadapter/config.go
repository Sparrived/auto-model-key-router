package mediaadapter

import (
	"fmt"
	"math"
	"net"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Sparrived/auto-model-key-router/internal/canonical"
)

// 协议取值：只有 native 与 chat_completions 两种内置协议；未配置一律回落 native。
const (
	ProtocolNative          = "native"
	ProtocolChatCompletions = "chat_completions"
)

const (
	ProfileOpenAI = "openai"
	ProfileFlow   = "flow"

	ParserAuto    = "auto"
	ParserGeneric = "generic"
	ParserFlow    = "flow"

	VideoTaskDefault = "default"
	VideoTaskSync    = "sync"
	VideoTaskAsync   = "async"
)

// Config 是 media_adapter 配置块的稀疏表示：指针为 nil 表示“未配置（继承）”。
//
// 与显式 "native" 严格区分：
//   - nil / JSON null / 空字符串：未配置，继续向供应商默认或系统默认继承；
//   - "native"：显式原生透传，取消继承到的 chat_completions 转换。
type Config struct {
	ImageGeneration     *string   `json:"image_generation,omitempty"`
	ImageEdit           *string   `json:"image_edit,omitempty"`
	VideoGeneration     *string   `json:"video_generation,omitempty"`
	Profile             *string   `json:"profile,omitempty"`
	ResponseParser      *string   `json:"response_parser,omitempty"`
	VideoTaskMode       *string   `json:"video_task_mode,omitempty"`
	FixedAspectRatio    *string   `json:"fixed_aspect_ratio,omitempty"`
	MaxN                *int      `json:"max_n,omitempty"`
	MaxImages           *int      `json:"max_images,omitempty"`
	MaxImageBytes       *int64    `json:"max_image_bytes,omitempty"`
	MaxTotalBytes       *int64    `json:"max_total_bytes,omitempty"`
	AllowedMediaOrigins *[]string `json:"allowed_media_origins,omitempty"`
	TaskTimeoutSeconds  *float64  `json:"task_timeout_seconds,omitempty"`
	ResultTTLSeconds    *float64  `json:"result_ttl_seconds,omitempty"`
	TaskTTLSeconds      *float64  `json:"task_ttl_seconds,omitempty"`
}

// EffectiveConfig 是完成 target > provider > 系统默认合并后的具体生效配置。
type EffectiveConfig struct {
	ImageGeneration     string
	ImageEdit           string
	VideoGeneration     string
	Profile             string
	ResponseParser      string // 具体解析器：generic 或 flow（auto 已按 profile 展开）
	VideoTaskMode       string
	FixedAspectRatio    string
	MaxN                int
	MaxImages           int
	MaxVideoImages      int
	MaxImageBytes       int64
	MaxTotalBytes       int64
	AllowedMediaOrigins []string
	TaskTimeout         time.Duration
	ResultTTL           time.Duration
	TaskTTL             time.Duration
}

// ParseConfig 解析并严格校验 canonical media_adapter 对象。
//
// nil、null 返回 (nil, nil)；空对象 {} 返回非 nil 的空 Config（合并时等同未配置）。
func ParseConfig(raw *canonical.Value) (*Config, error) {
	if raw == nil || raw.IsNull() {
		return nil, nil
	}
	if !raw.IsObject() {
		return nil, fmt.Errorf("media_adapter 必须是对象")
	}
	cfg := &Config{}
	for _, key := range raw.Obj.Keys() {
		val, _ := raw.Obj.Get(key)
		if val == nil || val.IsNull() {
			continue
		}
		switch key {
		case "image_generation", "image_edit", "video_generation":
			text, err := parseEnum(val, key, []string{ProtocolNative, ProtocolChatCompletions}, map[string]string{
				"chat/completions": ProtocolChatCompletions,
			})
			if err != nil {
				return nil, err
			}
			setStringField(cfg, key, text)
		case "profile":
			text, err := parseEnum(val, key, []string{ProfileOpenAI, ProfileFlow}, map[string]string{
				"generic": ProfileOpenAI, "flow2api": ProfileFlow,
			})
			if err != nil {
				return nil, err
			}
			setStringField(cfg, "profile", text)
		case "response_parser":
			text, err := parseEnum(val, key, []string{ParserAuto, ParserGeneric, ParserFlow}, map[string]string{
				"openai": ParserGeneric, "flow2api": ParserFlow,
			})
			if err != nil {
				return nil, err
			}
			setStringField(cfg, "response_parser", text)
		case "video_task_mode":
			text, err := parseEnum(val, key, []string{VideoTaskDefault, VideoTaskSync, VideoTaskAsync}, nil)
			if err != nil {
				return nil, err
			}
			setStringField(cfg, "video_task_mode", text)
		case "fixed_aspect_ratio":
			if !val.IsString() {
				return nil, fmt.Errorf("media_adapter.fixed_aspect_ratio 必须是宽高比字符串（如 1:1）")
			}
			ratio, err := NormalizeAspectRatio(val.Str)
			if err != nil {
				return nil, fmt.Errorf("media_adapter.fixed_aspect_ratio: %w", err)
			}
			if ratio != "" {
				cfg.FixedAspectRatio = &ratio
			}
		case "max_n":
			n, err := strictConfigInt(val, key, 1, 16)
			if err != nil {
				return nil, err
			}
			cfg.MaxN = &n
		case "max_images":
			n, err := strictConfigInt(val, key, 1, 32)
			if err != nil {
				return nil, err
			}
			cfg.MaxImages = &n
		case "max_image_bytes":
			n, err := strictConfigInt(val, key, 1024, 64<<20)
			if err != nil {
				return nil, err
			}
			v := int64(n)
			cfg.MaxImageBytes = &v
		case "max_total_bytes":
			n, err := strictConfigInt(val, key, 1024, 256<<20)
			if err != nil {
				return nil, err
			}
			v := int64(n)
			cfg.MaxTotalBytes = &v
		case "allowed_media_origins":
			if !val.IsArray() {
				return nil, fmt.Errorf("media_adapter.allowed_media_origins 必须是字符串数组")
			}
			origins := make([]string, 0, val.Len())
			seen := map[string]bool{}
			for _, item := range val.Items() {
				if !item.IsString() {
					return nil, fmt.Errorf("media_adapter.allowed_media_origins 元素必须是字符串")
				}
				origin, err := NormalizeOrigin(item.Str)
				if err != nil {
					return nil, fmt.Errorf("media_adapter.allowed_media_origins: %w", err)
				}
				if !seen[origin] {
					seen[origin] = true
					origins = append(origins, origin)
				}
			}
			sort.Strings(origins)
			cfg.AllowedMediaOrigins = &origins
		case "task_timeout_seconds":
			f, err := strictConfigFloat(val, key, 5, 7200)
			if err != nil {
				return nil, err
			}
			cfg.TaskTimeoutSeconds = &f
		case "result_ttl_seconds":
			f, err := strictConfigFloat(val, key, 60, 7*24*3600)
			if err != nil {
				return nil, err
			}
			cfg.ResultTTLSeconds = &f
		case "task_ttl_seconds":
			f, err := strictConfigFloat(val, key, 300, 30*24*3600)
			if err != nil {
				return nil, err
			}
			cfg.TaskTTLSeconds = &f
		default:
			return nil, fmt.Errorf("media_adapter 包含未知字段 %q", key)
		}
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func setStringField(cfg *Config, key string, value string) {
	if value == "" {
		return
	}
	v := value
	switch key {
	case "image_generation":
		cfg.ImageGeneration = &v
	case "image_edit":
		cfg.ImageEdit = &v
	case "video_generation":
		cfg.VideoGeneration = &v
	case "profile":
		cfg.Profile = &v
	case "response_parser":
		cfg.ResponseParser = &v
	case "video_task_mode":
		cfg.VideoTaskMode = &v
	}
}

func parseEnum(val *canonical.Value, field string, allowed []string, aliases map[string]string) (string, error) {
	if !val.IsString() {
		return "", fmt.Errorf("media_adapter.%s 必须是字符串", field)
	}
	text := strings.ToLower(strings.TrimSpace(val.Str))
	if text == "" {
		return "", nil
	}
	if alias, ok := aliases[text]; ok {
		text = alias
	}
	for _, choice := range allowed {
		if text == choice {
			return text, nil
		}
	}
	return "", fmt.Errorf("media_adapter.%s 非法取值 %q（可选：%s）", field, text, strings.Join(allowed, " / "))
}

func strictConfigInt(val *canonical.Value, field string, minV, maxV int) (int, error) {
	if !val.IsNumber() {
		return 0, fmt.Errorf("media_adapter.%s 必须是整数", field)
	}
	n, err := strconv.ParseInt(strings.TrimSpace(val.Num), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("media_adapter.%s 必须是整数", field)
	}
	if n < int64(minV) || n > int64(maxV) {
		return 0, fmt.Errorf("media_adapter.%s 必须在 %d..%d 之间", field, minV, maxV)
	}
	return int(n), nil
}

func strictConfigFloat(val *canonical.Value, field string, minV, maxV float64) (float64, error) {
	if !val.IsNumber() {
		return 0, fmt.Errorf("media_adapter.%s 必须是数字", field)
	}
	f, err := strconv.ParseFloat(val.Num, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, fmt.Errorf("media_adapter.%s 必须是有效数字", field)
	}
	if f < minV || f > maxV {
		return 0, fmt.Errorf("media_adapter.%s 必须在 %g..%g 之间", field, minV, maxV)
	}
	return f, nil
}

// Validate 校验当前 Config 内部的跨字段约束。
func (c *Config) Validate() error {
	if c == nil {
		return nil
	}
	if c.MaxImageBytes != nil && c.MaxTotalBytes != nil && *c.MaxImageBytes > *c.MaxTotalBytes {
		return fmt.Errorf("media_adapter.max_image_bytes 不能大于 max_total_bytes")
	}
	if c.ResultTTLSeconds != nil && c.TaskTTLSeconds != nil && *c.TaskTTLSeconds < *c.ResultTTLSeconds {
		return fmt.Errorf("media_adapter.task_ttl_seconds 不能小于 result_ttl_seconds（任务记录不能在成品过期前消失）")
	}
	return nil
}

// ToCanonical 渲染为 canonical 对象（只包含非 nil 的显式字段）。
func (c *Config) ToCanonical() *canonical.Value {
	out := canonical.NewObject()
	if c == nil {
		return out
	}
	putStr := func(key string, p *string) {
		if p != nil {
			out.SetKey(key, canonical.NewString(*p))
		}
	}
	putStr("image_generation", c.ImageGeneration)
	putStr("image_edit", c.ImageEdit)
	putStr("video_generation", c.VideoGeneration)
	putStr("profile", c.Profile)
	putStr("response_parser", c.ResponseParser)
	putStr("video_task_mode", c.VideoTaskMode)
	putStr("fixed_aspect_ratio", c.FixedAspectRatio)
	if c.MaxN != nil {
		out.SetKey("max_n", canonical.NewIntValue(int64(*c.MaxN)))
	}
	if c.MaxImages != nil {
		out.SetKey("max_images", canonical.NewIntValue(int64(*c.MaxImages)))
	}
	if c.MaxImageBytes != nil {
		out.SetKey("max_image_bytes", canonical.NewIntValue(*c.MaxImageBytes))
	}
	if c.MaxTotalBytes != nil {
		out.SetKey("max_total_bytes", canonical.NewIntValue(*c.MaxTotalBytes))
	}
	if c.AllowedMediaOrigins != nil {
		items := make([]*canonical.Value, 0, len(*c.AllowedMediaOrigins))
		for _, origin := range *c.AllowedMediaOrigins {
			items = append(items, canonical.NewString(origin))
		}
		out.SetKey("allowed_media_origins", canonical.NewArray(items...))
	}
	putFloat := func(key string, p *float64) {
		if p != nil {
			out.SetKey(key, canonical.NewFloat(*p))
		}
	}
	putFloat("task_timeout_seconds", c.TaskTimeoutSeconds)
	putFloat("result_ttl_seconds", c.ResultTTLSeconds)
	putFloat("task_ttl_seconds", c.TaskTTLSeconds)
	return out
}

// Clone 深拷贝 Config。
func (c *Config) Clone() *Config {
	if c == nil {
		return nil
	}
	cloned, _ := ParseConfig(c.ToCanonical())
	return cloned
}

// MergeCanonical 按“字段级继承”合并 media_adapter 补丁，供管理 API / configops 复用。
//
//   - patch == nil：保持 base 不变；
//   - patch 为 JSON null：清空整块 media_adapter（返回 nil，恢复系统默认 native）；
//   - patch 为对象：合并到 base；patch 内某字段为 null 或空串表示清除该字段（恢复继承），
//     显式 "native" 则作为字符串保留（显式禁用继承的转换）。
func MergeCanonical(base, patch *canonical.Value) (*canonical.Value, error) {
	if patch == nil {
		if base == nil || base.IsNull() {
			return nil, nil
		}
		return base.Clone(), nil
	}
	if patch.IsNull() {
		return nil, nil
	}
	if !patch.IsObject() {
		return nil, fmt.Errorf("media_adapter 必须是对象或 null")
	}
	merged := canonical.NewObject()
	if base != nil && base.IsObject() {
		for _, k := range base.Obj.Keys() {
			v, _ := base.Obj.Get(k)
			if v != nil {
				merged.SetKey(k, v.Clone())
			}
		}
	}
	for _, k := range patch.Obj.Keys() {
		v, _ := patch.Obj.Get(k)
		if v == nil || v.IsNull() || (v.IsString() && strings.TrimSpace(v.Str) == "") {
			merged.DeleteKey(k)
		} else {
			merged.SetKey(k, v.Clone())
		}
	}
	if merged.Obj.Len() == 0 {
		return nil, nil
	}
	cfg, err := ParseConfig(merged)
	if err != nil {
		return nil, err
	}
	out := cfg.ToCanonical()
	if out.Obj.Len() == 0 {
		return nil, nil
	}
	return out, nil
}

// Merge 返回 target 覆盖 provider 后的稀疏 Config（不填系统默认，便于追踪继承来源）。
func Merge(provider, target *Config) *Config {
	out := &Config{}
	if provider != nil {
		*out = *provider.Clone()
	}
	if target == nil {
		return out
	}
	copyStr := func(dst **string, src *string) {
		if src != nil {
			v := *src
			*dst = &v
		}
	}
	copyStr(&out.ImageGeneration, target.ImageGeneration)
	copyStr(&out.ImageEdit, target.ImageEdit)
	copyStr(&out.VideoGeneration, target.VideoGeneration)
	copyStr(&out.Profile, target.Profile)
	copyStr(&out.ResponseParser, target.ResponseParser)
	copyStr(&out.VideoTaskMode, target.VideoTaskMode)
	copyStr(&out.FixedAspectRatio, target.FixedAspectRatio)
	if target.MaxN != nil {
		v := *target.MaxN
		out.MaxN = &v
	}
	if target.MaxImages != nil {
		v := *target.MaxImages
		out.MaxImages = &v
	}
	if target.MaxImageBytes != nil {
		v := *target.MaxImageBytes
		out.MaxImageBytes = &v
	}
	if target.MaxTotalBytes != nil {
		v := *target.MaxTotalBytes
		out.MaxTotalBytes = &v
	}
	if target.AllowedMediaOrigins != nil {
		origins := append([]string{}, (*target.AllowedMediaOrigins)...)
		out.AllowedMediaOrigins = &origins
	}
	if target.TaskTimeoutSeconds != nil {
		v := *target.TaskTimeoutSeconds
		out.TaskTimeoutSeconds = &v
	}
	if target.ResultTTLSeconds != nil {
		v := *target.ResultTTLSeconds
		out.ResultTTLSeconds = &v
	}
	if target.TaskTTLSeconds != nil {
		v := *target.TaskTTLSeconds
		out.TaskTTLSeconds = &v
	}
	return out
}

// Resolve 计算 target 覆盖 provider 后的完整生效配置。
func Resolve(provider, target *Config) (EffectiveConfig, error) {
	m := Merge(provider, target)
	eff := EffectiveConfig{
		ImageGeneration: valueOr(m.ImageGeneration, ProtocolNative),
		ImageEdit:       valueOr(m.ImageEdit, ProtocolNative),
		VideoGeneration: valueOr(m.VideoGeneration, ProtocolNative),
		Profile:         valueOr(m.Profile, ProfileOpenAI),
		VideoTaskMode:   valueOr(m.VideoTaskMode, VideoTaskDefault),
		MaxImageBytes:   20 << 20,
		MaxTotalBytes:   48 << 20,
		TaskTimeout:     1800 * time.Second,
		ResultTTL:       3600 * time.Second,
		TaskTTL:         24 * time.Hour,
	}
	parser := valueOr(m.ResponseParser, ParserAuto)
	switch parser {
	case ParserAuto:
		if eff.Profile == ProfileFlow {
			eff.ResponseParser = ParserFlow
		} else {
			eff.ResponseParser = ParserGeneric
		}
	default:
		eff.ResponseParser = parser
	}
	if m.MaxN != nil {
		eff.MaxN = *m.MaxN
	} else if eff.Profile == ProfileFlow {
		eff.MaxN = 4
	} else {
		// 通用 Chat Completions 上游不保证支持一次多张图；默认只允许 n=1，拒绝静默少给。
		eff.MaxN = 1
	}
	eff.MaxImages = 10
	eff.MaxVideoImages = 3
	if m.MaxImages != nil {
		eff.MaxImages = *m.MaxImages
		eff.MaxVideoImages = *m.MaxImages
	}
	if m.MaxImageBytes != nil {
		eff.MaxImageBytes = *m.MaxImageBytes
	}
	if m.MaxTotalBytes != nil {
		eff.MaxTotalBytes = *m.MaxTotalBytes
	}
	if eff.MaxImageBytes > eff.MaxTotalBytes {
		return EffectiveConfig{}, fmt.Errorf("media_adapter 生效配置冲突：max_image_bytes (%d) 大于 max_total_bytes (%d)", eff.MaxImageBytes, eff.MaxTotalBytes)
	}
	if m.TaskTimeoutSeconds != nil {
		eff.TaskTimeout = time.Duration(*m.TaskTimeoutSeconds * float64(time.Second))
	}
	if m.ResultTTLSeconds != nil {
		eff.ResultTTL = time.Duration(*m.ResultTTLSeconds * float64(time.Second))
	}
	if m.TaskTTLSeconds != nil {
		eff.TaskTTL = time.Duration(*m.TaskTTLSeconds * float64(time.Second))
	}
	if eff.TaskTTL < eff.ResultTTL {
		return EffectiveConfig{}, fmt.Errorf("media_adapter 生效配置冲突：task_ttl_seconds 小于 result_ttl_seconds")
	}
	if m.FixedAspectRatio != nil {
		ratio, err := NormalizeAspectRatio(*m.FixedAspectRatio)
		if err != nil {
			return EffectiveConfig{}, err
		}
		eff.FixedAspectRatio = ratio
	}
	eff.AllowedMediaOrigins = append([]string(nil), valueSlice(m.AllowedMediaOrigins)...)
	for _, protocol := range []string{eff.ImageGeneration, eff.ImageEdit, eff.VideoGeneration} {
		if protocol != ProtocolNative && protocol != ProtocolChatCompletions {
			return EffectiveConfig{}, fmt.Errorf("非法媒体协议 %q", protocol)
		}
	}
	return eff, nil
}

func valueOr(p *string, fallback string) string {
	if p == nil || *p == "" {
		return fallback
	}
	return *p
}

func valueSlice(p *[]string) []string {
	if p == nil {
		return nil
	}
	return *p
}

// ProtocolFor 返回某入站路径（不含 /v1/ 前缀）的生效媒体协议；非适配目标路径返回 native。
func (e EffectiveConfig) ProtocolFor(path string) string {
	switch strings.Trim(path, "/") {
	case "images/generations":
		return e.ImageGeneration
	case "images/edits":
		return e.ImageEdit
	case "videos", "videos/generations":
		return e.VideoGeneration
	default:
		return ProtocolNative
	}
}

// IsMediaCreationPath 报告路径是否属于可配置媒体协议转换的入口（不含 variations、查询、下载）。
func IsMediaCreationPath(path string) bool {
	switch strings.Trim(path, "/") {
	case "images/generations", "images/edits", "videos", "videos/generations":
		return true
	default:
		return false
	}
}

// NormalizeOrigin 把 URL 归一化成 scheme://host[:port]（去默认端口、小写 host、禁路径/query/凭据）。
func NormalizeOrigin(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", fmt.Errorf("无效的媒体 origin")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("媒体 origin 协议必须是 http 或 https")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return "", fmt.Errorf("媒体 origin 只能包含协议、主机和端口，不能含路径、query 或凭据")
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return "", fmt.Errorf("媒体 origin 缺少主机")
	}
	port := u.Port()
	if port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return "", fmt.Errorf("媒体 origin 端口无效")
		}
	}
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		port = ""
	}
	if strings.Contains(host, ":") {
		if port != "" {
			return scheme + "://" + net.JoinHostPort(host, port), nil
		}
		return scheme + "://[" + host + "]", nil
	}
	if port != "" {
		return scheme + "://" + host + ":" + port, nil
	}
	return scheme + "://" + host, nil
}

// OriginOf 返回任意 http(s) URL 的规范化 origin（不限制其 path/query）。
func OriginOf(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Hostname() == "" {
		return "", fmt.Errorf("URL 无效")
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		port = ""
	}
	if strings.Contains(host, ":") {
		if port != "" {
			return scheme + "://" + net.JoinHostPort(host, port), nil
		}
		return scheme + "://[" + host + "]", nil
	}
	if port != "" {
		return scheme + "://" + host + ":" + port, nil
	}
	return scheme + "://" + host, nil
}

var ratioPattern = regexp.MustCompile(`^(\d{1,4}):(\d{1,4})$`)

// NormalizeAspectRatio 校验并约分 "W:H" 宽高比。
func NormalizeAspectRatio(raw string) (string, error) {
	text := strings.TrimSpace(raw)
	if text == "" || strings.EqualFold(text, "auto") {
		return "", nil
	}
	m := ratioPattern.FindStringSubmatch(text)
	if m == nil {
		return "", fmt.Errorf("宽高比格式无效（应为 W:H，例如 16:9）")
	}
	w, _ := strconv.Atoi(m[1])
	h, _ := strconv.Atoi(m[2])
	if w < 1 || h < 1 {
		return "", fmt.Errorf("宽高比数值必须为正整数")
	}
	g := gcd(w, h)
	return strconv.Itoa(w/g) + ":" + strconv.Itoa(h/g), nil
}

func gcd(a, b int) int {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}
