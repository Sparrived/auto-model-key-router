package mediaadapter

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
)

// 本文件实现参数预设（profile），只负责“参数怎么映射、参数能力边界是什么”，
// 绝不决定“是否做协议转换”。协议完全由 media_adapter 配置决定。

type aspectOption struct {
	ratio string
	value float64
}

// Flow2API model_resolver.py 支持的 14 种宽高比（imageConfig.aspectRatio 均接受 W:H 写法）。
var flowAspectOptions = []aspectOption{
	{"1:1", 1.0},
	{"16:9", 16.0 / 9.0},
	{"9:16", 9.0 / 16.0},
	{"4:3", 4.0 / 3.0},
	{"3:4", 3.0 / 4.0},
	{"3:2", 3.0 / 2.0},
	{"2:3", 2.0 / 3.0},
	{"4:5", 4.0 / 5.0},
	{"5:4", 5.0 / 4.0},
	{"21:9", 21.0 / 9.0},
	{"1:4", 1.0 / 4.0},
	{"4:1", 4.0 / 1.0},
	{"1:8", 1.0 / 8.0},
	{"8:1", 8.0 / 1.0},
}

var sizePattern = regexp.MustCompile(`^(\d{1,5})\s*[xX]\s*(\d{1,5})$`)

// AspectFromOpenAISize 把 OpenAI size（如 1024x1024、1536x1024）映射为宽高比。
//
// 注意：这里只映射“宽高比”，绝不推断或放大 imageSize/分辨率档位。非标准比例取与
// Flow2API model_resolver 相同的最近比例（绝对差最小），属于近似映射，不保证精确像素。
func AspectFromOpenAISize(size string) (string, error) {
	text := strings.TrimSpace(size)
	if text == "" || strings.EqualFold(text, "auto") {
		return "", nil
	}
	m := sizePattern.FindStringSubmatch(text)
	if m == nil {
		return "", fmt.Errorf("size 格式无效：%q（应为 WIDTHxHEIGHT 或 auto，例如 1024x1024）", text)
	}
	w, _ := strconv.Atoi(m[1])
	h, _ := strconv.Atoi(m[2])
	if w < 1 || h < 1 || w > 16384 || h > 16384 {
		return "", fmt.Errorf("size 宽高必须在 1..16384 之间")
	}
	return NearestAspect(float64(w) / float64(h)), nil
}

// NearestAspect 返回与给定宽高比最接近的支持比例。
func NearestAspect(ratio float64) string {
	best := flowAspectOptions[0].ratio
	bestDiff := math.Abs(ratio - flowAspectOptions[0].value)
	for _, opt := range flowAspectOptions[1:] {
		diff := math.Abs(ratio - opt.value)
		if diff < bestDiff-1e-9 {
			bestDiff = diff
			best = opt.ratio
		}
	}
	return best
}

// flowFixedAspectSuffixes 对应 generation_handler.MODEL_CONFIG 中固定宽高比模型的后缀。
var flowFixedAspectSuffixes = []struct {
	suffix string
	ratio  string
}{
	{"-four-three", "4:3"}, {"-three-four", "3:4"}, {"-three-two", "3:2"}, {"-two-three", "2:3"},
	{"-four-five", "4:5"}, {"-five-four", "5:4"}, {"-one-four", "1:4"}, {"-four-one", "4:1"},
	{"-one-eight", "1:8"}, {"-eight-one", "1:8"}, {"-landscape", "16:9"}, {"-portrait", "9:16"},
	{"-square", "1:1"}, {"-ultrawide", "21:9"},
}

// FixedAspectForModel 返回目标上游模型的固定宽高比（空串表示非固定比例）。
//
// 显式 fixed_aspect_ratio 配置优先；否则在 Flow 预设下按 MODEL_CONFIG 的固定后缀识别
// gemini-* 固定比例模型（如 gemini-3.1-flash-image-square -> 1:1）。这只是参数能力元数据，
// 与是否启用协议转换无关。
func FixedAspectForModel(profile, upstreamModel, configured string) string {
	if configured != "" {
		return configured
	}
	if profile != ProfileFlow {
		return ""
	}
	name := strings.ToLower(strings.TrimSpace(upstreamModel))
	if !strings.HasPrefix(name, "gemini-") {
		return ""
	}
	for _, suffix := range []string{"-2k", "-4k", "-8k"} {
		name = strings.TrimSuffix(name, suffix)
	}
	for _, item := range flowFixedAspectSuffixes {
		if strings.HasSuffix(name, item.suffix) {
			return item.ratio
		}
	}
	return ""
}

// ValidateImageQuality 校验 OpenAI quality。
//
// Flow2API 源码 model_resolver.py 的 OPENAI_QUALITY_MAP 会把 medium/high/hd 映射为
// 2K/4K upsample 放大档位（额外消耗积分）。为避免“普通生成被悄悄升级成付费高清放大”，
// 这里只放行不触发放大的档位（auto/standard/low），其余明确 400 拒绝，且从不把 quality
// 原样透传给 Flow2API。
func ValidateImageQuality(profile, quality string) error {
	q := strings.ToLower(strings.TrimSpace(quality))
	if q == "" || q == "auto" || q == "standard" || q == "low" {
		return nil
	}
	if profile == ProfileFlow {
		return fmt.Errorf("Flow2API 会把 quality=%s 映射为额外消耗积分的 2K/4K 放大档位；适配器不隐式放大，请省略 quality 或使用 auto/standard（高清档位请显式选择上游对应模型）", q)
	}
	return fmt.Errorf("Chat Completions 媒体适配不支持 quality=%s（仅支持 auto/standard/low）", q)
}

// ValidateBackground 校验背景语义：auto/opaque 可由普通非透明生成满足；内置 Chat 适配器
// 无法保证 alpha 通道（上游可能回退 JPEG），显式拒绝 transparent 而不是静默忽略。
func ValidateBackground(background string) error {
	b := strings.ToLower(strings.TrimSpace(background))
	switch b {
	case "", "auto", "opaque":
		return nil
	default:
		return fmt.Errorf("Chat Completions 媒体适配无法保证 background=%s 的背景/透明度语义（上游可能输出 JPEG），未发起生成请求", b)
	}
}

// ValidateOutputFormat 校验显式输出格式。webp 编码器不在内置标准库中，明确拒绝而不是谎报。
func ValidateOutputFormat(outputFormat string) error {
	f := strings.ToLower(strings.TrimSpace(outputFormat))
	switch f {
	case "", "png", "jpeg", "jpg":
		return nil
	default:
		return fmt.Errorf("output_format=%s 不受内置媒体适配器支持（支持 png / jpeg 或省略以保留上游格式）", f)
	}
}

// ParsePositiveInt 解析 JSON 数字或 multipart 数字字符串形式的正整数（拒绝布尔与小数）。
func ParsePositiveInt(raw string) (int, error) {
	text := strings.TrimSpace(raw)
	n, err := strconv.Atoi(text)
	if err != nil {
		return 0, fmt.Errorf("必须是整数")
	}
	return n, nil
}

// VideoDurationRule 返回视频时长约束（min/max 或离散档位）。
type videoDurationRule struct {
	min       int
	max       int
	allowed   []int
	checkList bool
}

func videoDurationForModel(profile, upstreamModel string) (videoDurationRule, error) {
	if profile == ProfileFlow {
		name := strings.ToLower(upstreamModel)
		switch {
		case strings.HasPrefix(name, "omni-1.2-flash-extend"):
			return videoDurationRule{min: 3, max: 10}, nil
		case strings.HasPrefix(name, "omni-1.2-flash"):
			return videoDurationRule{min: 3, max: 15}, nil
		case strings.HasPrefix(name, "omni-1.1-flash"):
			return videoDurationRule{allowed: []int{4, 6, 8, 10}, checkList: true}, nil
		case strings.HasPrefix(name, "veo-3.1-") || strings.HasPrefix(name, "veo_3_1_"):
			return videoDurationRule{allowed: []int{4, 6, 8}, checkList: true}, nil
		default:
			// Flow 其他模型未声明支持时长参数；若调用方显式传入时长则拒绝，避免上游静默忽略。
			return videoDurationRule{}, nil
		}
	}
	// 通用 OpenAI Chat 预设：接受常见 1..60 秒，交由上游校验账号实际能力。
	return videoDurationRule{min: 1, max: 60}, nil
}

func (r videoDurationRule) validate(seconds int) error {
	if r.min == 0 && !r.checkList {
		return fmt.Errorf("该视频模型不支持显式指定 seconds/duration（上游会忽略或静默改值）")
	}
	if r.checkList {
		for _, allowed := range r.allowed {
			if seconds == allowed {
				return nil
			}
		}
		return fmt.Errorf("视频时长 %d 秒不受支持（支持档位：%v）", seconds, r.allowed)
	}
	if seconds < r.min || seconds > r.max {
		return fmt.Errorf("视频时长必须在 %d..%d 秒之间（实得 %d）", r.min, r.max, seconds)
	}
	return nil
}

// VideoResolutionImageSize 把 resolution 映射为 generationConfig.imageConfig.imageSize。
// 返回空串表示省略 imageSize（上游默认 720p）。
func VideoResolutionImageSize(profile, upstreamModel, resolution string) (string, error) {
	r := strings.ToLower(strings.TrimSpace(resolution))
	if r == "" || r == "auto" {
		return "", nil
	}
	if profile == ProfileFlow {
		switch r {
		case "720p":
			return "", nil
		case "360p":
			if strings.HasPrefix(strings.ToLower(upstreamModel), "omni-1.2-flash") {
				return "360p", nil
			}
			return "", fmt.Errorf("resolution=360p 仅 Omni 1.2 Flash 视频模型支持；其他模型不会被静默忽略或降级")
		default:
			return "", fmt.Errorf("resolution=%s 不受支持（避免触发额外积分放大，仅支持 360p/720p）", r)
		}
	}
	switch r {
	case "360p", "720p":
		return r, nil
	default:
		return "", fmt.Errorf("resolution=%s 不受通用 Chat 视频适配支持（仅 360p/720p）", r)
	}
}

// VideoAspectRatio 把 size / aspect_ratio 归一成视频横竖屏比例（16:9 或 9:16）。
func VideoAspectRatio(size, aspectRatio string) (string, error) {
	fromSize := ""
	if strings.TrimSpace(size) != "" {
		mapped, err := AspectFromOpenAISize(size)
		if err != nil {
			return "", err
		}
		if mapped != "" {
			if mapped == "9:16" || (strings.Contains(mapped, ":") && ratioLessThanOne(mapped)) {
				fromSize = "9:16"
			} else {
				fromSize = "16:9"
			}
		}
	}
	fromAspect := ""
	if text := strings.TrimSpace(aspectRatio); text != "" {
		norm, err := NormalizeAspectRatio(text)
		if err != nil {
			// 兼容 landscape / portrait 写法
			switch strings.ToLower(text) {
			case "landscape":
				norm = "16:9"
			case "portrait":
				norm = "9:16"
			default:
				return "", err
			}
		}
		if norm == "" {
			fromAspect = ""
		} else if norm == "16:9" || norm == "landscape" {
			fromAspect = "16:9"
		} else if norm == "9:16" || norm == "portrait" {
			fromAspect = "9:16"
		} else {
			return "", fmt.Errorf("视频仅支持横屏 16:9 或竖屏 9:16（实得 %s）", aspectRatio)
		}
	}
	if fromSize != "" && fromAspect != "" && fromSize != fromAspect {
		return "", fmt.Errorf("size（%s）与 aspect_ratio（%s）方向冲突", fromSize, fromAspect)
	}
	if fromAspect != "" {
		return fromAspect, nil
	}
	if fromSize != "" {
		return fromSize, nil
	}
	return "", nil
}

func ratioLessThanOne(ratio string) bool {
	parts := strings.SplitN(ratio, ":", 2)
	if len(parts) != 2 {
		return false
	}
	w, _ := strconv.Atoi(parts[0])
	h, _ := strconv.Atoi(parts[1])
	return h > 0 && w < h
}
