package mediaadapter

import (
	"net/http"
	"strings"
)

var imageEditFields = map[string]bool{
	"image": true, "image[]": true, "images": true, "images[]": true,
}

var imageGenFields = map[string]bool{
	"image": true, "image[]": true, "images": true, "images[]": true,
}

// PrepareImageRequest 把 /v1/images/generations 或 /v1/images/edits 转换为 Chat 载荷。
//
// opts.UpstreamModel 应为解析后的实际上游模型 ID（由调用方在 ChatBody 时使用）。
// 所有不支持或会改变关键语义的参数都在发上游之前明确返回 4xx，绝不静默丢弃。
func PrepareImageRequest(opts BuildOptions) (*PreparedMediaRequest, *Error) {
	path := strings.Trim(opts.InboundPath, "/")
	var fieldSet map[string]bool
	switch path {
	case "images/generations":
		fieldSet = imageGenFields
	case "images/edits":
		fieldSet = imageEditFields
	default:
		return nil, NewError(http.StatusBadRequest, "invalid_endpoint", StageClientValidation, "不支持的图像适配入口 %s", path)
	}
	eff := opts.Config
	form, ferr := parseRawMediaForm(opts, fieldSet)
	if ferr != nil {
		return nil, ferr
	}
	if form.hasMask {
		return nil, NewError(http.StatusBadRequest, "unsupported_parameter", StageCapability, "目标 Chat Completions 适配器不支持 mask 局部重绘参数；已拒绝且未发起生成请求（请勿把 mask 当作普通参考图）")
	}

	prompt := form.fields["prompt"]
	if strings.TrimSpace(prompt) == "" {
		return nil, NewError(http.StatusBadRequest, "invalid_prompt", StageClientValidation, "prompt 不能为空")
	}

	n := 1
	if rawN, present := form.fields["n"]; present && strings.TrimSpace(rawN) != "" {
		// JSON n 必须是整数数字而非布尔或小数；parseRawMediaForm 对 JSON 数字已存原样文本。
		parsed, perr := parseIntParam(rawN, "n")
		if perr != nil {
			return nil, perr
		}
		n = parsed
	}
	if n < 1 {
		return nil, NewError(http.StatusBadRequest, "invalid_parameter", StageClientValidation, "n 必须大于等于 1")
	}
	if n > eff.MaxN {
		return nil, NewError(http.StatusBadRequest, "unsupported_parameter", StageCapability,
			"当前适配目标不支持一次生成 n=%d 张图片（上限 %d）；适配器不会静默只生成一张，也不会展开成多次收费请求", n, eff.MaxN)
	}

	quality := form.fields["quality"]
	if err := ValidateImageQuality(eff.Profile, quality); err != nil {
		return nil, NewError(http.StatusBadRequest, "unsupported_parameter", StageCapability, "%s", err.Error())
	}
	background := form.fields["background"]
	if err := ValidateBackground(background); err != nil {
		return nil, NewError(http.StatusBadRequest, "unsupported_parameter", StageCapability, "%s", err.Error())
	}
	outputFormat := form.fields["output_format"]
	if err := ValidateOutputFormat(outputFormat); err != nil {
		return nil, NewError(http.StatusBadRequest, "unsupported_output_format", StageCapability, "%s", err.Error())
	}
	responseFormat := strings.ToLower(strings.TrimSpace(form.fields["response_format"]))
	switch responseFormat {
	case "", "url", "b64_json":
	default:
		return nil, NewError(http.StatusBadRequest, "invalid_parameter", StageClientValidation, "response_format 仅支持 url 或 b64_json（实得 %q）", form.fields["response_format"])
	}

	size := strings.TrimSpace(form.fields["size"])
	aspectRatio, err := AspectFromOpenAISize(size)
	if err != nil {
		return nil, NewError(http.StatusBadRequest, "invalid_size", StageClientValidation, "%s", err.Error())
	}
	fixedAspect := FixedAspectForModel(eff.Profile, opts.UpstreamModel, eff.FixedAspectRatio)
	if fixedAspect != "" && aspectRatio != "" && fixedAspect != aspectRatio {
		return nil, NewError(http.StatusBadRequest, "size_conflict", StageCapability,
			"目标上游模型固定宽高比为 %s，请求 size（%s）对应宽高比为 %s；请改用匹配比例的 size、省略 size 或使用非固定比例目标",
			fixedAspect, size, aspectRatio)
	}

	maxRefs := eff.MaxImages
	if len(form.images) > maxRefs {
		return nil, NewError(http.StatusBadRequest, "too_many_images", StageCapability,
			"参考图片数量 %d 超过当前目标上限 %d", len(form.images), maxRefs)
	}
	if path == "images/generations" && len(form.images) > 0 && eff.Profile != ProfileFlow {
		// 通用 Chat 桥同样接受多模态参考图，故不额外拒绝；显式保留注释说明是有意支持。
	}

	imageConfig := map[string]any{}
	if fixedAspect != "" && aspectRatio == "" {
		// 固定比例模型未给 size 时不覆盖其内置比例（保持上游模型定义）。
	} else if aspectRatio != "" {
		imageConfig["aspectRatio"] = aspectRatio
	}
	if responseFormat == "" {
		responseFormat = "url"
	}
	if strings.EqualFold(outputFormat, "jpg") {
		outputFormat = "jpeg"
	}
	prepared := &PreparedMediaRequest{
		Prompt:         prompt, // 原样保留 UTF-8 中文与内部空白
		N:              n,
		Size:           size,
		ResponseFormat: responseFormat,
		OutputFormat:   strings.ToLower(strings.TrimSpace(outputFormat)),
	}
	if user, ok := form.fields["user"]; ok {
		user = strings.TrimSpace(user)
		if user != "" {
			prepared.User = user
		}
	}
	if len(imageConfig) > 0 {
		prepared.GenerationConfig = map[string]any{"imageConfig": imageConfig}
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
