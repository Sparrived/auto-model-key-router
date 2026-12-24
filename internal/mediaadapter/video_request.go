package mediaadapter

import (
	"net/http"
	"strconv"
	"strings"
)

var videoFields = map[string]bool{
	"image": true, "image[]": true, "images": true, "images[]": true,
	"input_reference": true, "input_reference[]": true,
	"reference_image": true, "reference_images": true, "reference_images[]": true,
}

// PrepareVideoRequest 把 /v1/videos 或 /v1/videos/generations 转换为 Chat 载荷。
//
// Flow2API 的真实参数入口（依据 ebb4eb6 model_resolver.py / routes.py 核实）：
//   - 时长：generationConfig.videoConfig.durationSeconds（或 durationSeconds/duration），
//     omni-1.2-flash 允许 3..15 秒（超出会被上游静默改成 8 秒，因此适配器提前 400 拦截）；
//   - 横竖屏：generationConfig.imageConfig.aspectRatio（16:9 -> landscape，9:16 -> portrait）；
//   - 分辨率：generationConfig.imageConfig.imageSize = "360p" 选择 -360p 变体，省略为默认 720p；
//   - 参考图：messages 最后一条 user 消息 content 中的 image_url 块（Omni 支持 0..3 张）。
func PrepareVideoRequest(opts BuildOptions) (*PreparedMediaRequest, *Error) {
	path := strings.Trim(opts.InboundPath, "/")
	if path != "videos" && path != "videos/generations" {
		return nil, NewError(http.StatusBadRequest, "invalid_endpoint", StageClientValidation, "不支持的视频适配入口 %s", path)
	}
	eff := opts.Config
	form, ferr := parseRawMediaForm(opts, videoFields)
	if ferr != nil {
		return nil, ferr
	}
	prompt := form.fields["prompt"]
	if strings.TrimSpace(prompt) == "" {
		return nil, NewError(http.StatusBadRequest, "invalid_prompt", StageClientValidation, "prompt 不能为空")
	}

	if strings.TrimSpace(form.fields["negative_prompt"]) != "" {
		return nil, NewError(http.StatusBadRequest, "unsupported_parameter", StageCapability,
			"上游 Chat Completions 入口不支持 negative_prompt，已拒绝而不是静默忽略")
	}
	if _, hasAudio := form.hasField["enable_audio"]; hasAudio {
		return nil, NewError(http.StatusBadRequest, "unsupported_parameter", StageCapability,
			"上游 Chat Completions 入口不支持显式 enable_audio 开关（音频由上游模型原生决定），已拒绝而不是静默忽略")
	}
	// 冲突检测：input_reference 与 reference_images 同时给出时允许（统一按顺序合并）；
	// seconds 与 duration 同时给出且不同则明确报冲突。
	secondsText := strings.TrimSpace(form.fields["seconds"])
	durationText := strings.TrimSpace(form.fields["duration"])
	seconds := 0
	if secondsText != "" {
		n, perr := parseIntParam(secondsText, "seconds")
		if perr != nil {
			return nil, perr
		}
		seconds = n
	}
	if durationText != "" {
		n, perr := parseIntParam(durationText, "duration")
		if perr != nil {
			return nil, perr
		}
		if seconds != 0 && seconds != n {
			return nil, NewError(http.StatusBadRequest, "conflicting_parameters", StageClientValidation, "seconds（%d）与 duration（%d）冲突", seconds, n)
		}
		seconds = n
	}
	rule, _ := videoDurationForModel(eff.Profile, opts.UpstreamModel)
	secondsOut := ""
	if seconds != 0 {
		if err := rule.validate(seconds); err != nil {
			return nil, NewError(http.StatusBadRequest, "unsupported_parameter", StageCapability, "%s", err.Error())
		}
		secondsOut = strconv.Itoa(seconds)
	} else if eff.Profile == ProfileFlow && strings.HasPrefix(strings.ToLower(opts.UpstreamModel), "omni-1.2-flash") {
		// model_resolver.py：omni-1.2-flash 未给时长时默认 8 秒。
		secondsOut = "8"
	}

	size := strings.TrimSpace(form.fields["size"])
	videoAspect, err := VideoAspectRatio(size, form.fields["aspect_ratio"])
	if err != nil {
		return nil, NewError(http.StatusBadRequest, "unsupported_parameter", StageCapability, "%s", err.Error())
	}
	resolution := strings.TrimSpace(form.fields["resolution"])
	imageSize, err := VideoResolutionImageSize(eff.Profile, opts.UpstreamModel, resolution)
	if err != nil {
		return nil, NewError(http.StatusBadRequest, "unsupported_parameter", StageCapability, "%s", err.Error())
	}

	maxRefs := eff.MaxVideoImages
	if len(form.images) > maxRefs {
		return nil, NewError(http.StatusBadRequest, "too_many_images", StageCapability,
			"视频参考图片数量 %d 超过当前目标上限 %d（Omni 上限为 3 张）", len(form.images), maxRefs)
	}

	imageConfig := map[string]any{}
	if videoAspect != "" {
		imageConfig["aspectRatio"] = videoAspect
	}
	if imageSize != "" {
		imageConfig["imageSize"] = imageSize
	}
	genConfig := map[string]any{}
	if len(imageConfig) > 0 {
		genConfig["imageConfig"] = imageConfig
	}
	if seconds > 0 {
		genConfig["videoConfig"] = map[string]any{"durationSeconds": seconds}
	}

	prepared := &PreparedMediaRequest{
		Prompt:     prompt,
		Size:       size,
		Seconds:    secondsOut,
		Resolution: resolution,
	}
	if len(genConfig) > 0 {
		prepared.GenerationConfig = genConfig
	}
	if len(form.images) > 0 {
		uris, ierr := materializeImages(opts.Ctx, form.images, eff, opts.BaseURL, opts.Fetcher)
		if ierr != nil {
			return nil, ierr
		}
		prepared.Images = uris
	}
	return prepared, nil
}
