package mediaadapter

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/Sparrived/auto-model-key-router/internal/canonical"
)

// BuildOptions 是一次下游媒体请求转换为 Chat Completions 的输入。
type BuildOptions struct {
	Ctx           context.Context
	Fetcher       Fetcher
	Config        EffectiveConfig
	UpstreamModel string
	BaseURL       string
	InboundPath   string
	ContentType   string
	RawBody       []byte
	Payload       *canonical.Value // JSON 对象；multipart 时为 nil
}

// PreparedMediaRequest 是与具体上游模型解耦的多模态 Chat 载荷。
//
// 图片已在转换阶段经真实 MIME 校验并规范化为 data URI；因此它既可以立即生成 Chat body，
// 也可以作为异步视频任务的持久化载荷，重启后无需重新下载用户参考图、也不含任何凭据。
type PreparedMediaRequest struct {
	Prompt           string         `json:"prompt"`
	Images           []string       `json:"images,omitempty"`
	GenerationConfig map[string]any `json:"generation_config,omitempty"`
	N                int            `json:"n,omitempty"`
	User             string         `json:"user,omitempty"`
	Seconds          string         `json:"seconds,omitempty"`
	Size             string         `json:"size,omitempty"`
	Resolution       string         `json:"resolution,omitempty"`
	ResponseFormat   string         `json:"response_format,omitempty"`
	OutputFormat     string         `json:"output_format,omitempty"`
}

// ChatBody 生成发往上游 /v1/chat/completions 的 JSON 请求体。
//
// model 使用实际命中目标的 upstream_model（不是 AMKR 对外模型别名）；
// stream 恒为 false；无参考图时 content 为纯字符串，有参考图时 text 在前、image_url 按原顺序在后。
func (p *PreparedMediaRequest) ChatBody(upstreamModel string) ([]byte, error) {
	if strings.TrimSpace(upstreamModel) == "" {
		return nil, errors.New("上游模型 ID 不能为空")
	}
	var content any
	if len(p.Images) == 0 {
		content = p.Prompt
	} else {
		blocks := make([]map[string]any, 0, len(p.Images)+1)
		if p.Prompt != "" {
			blocks = append(blocks, map[string]any{"type": "text", "text": p.Prompt})
		}
		for _, uri := range p.Images {
			blocks = append(blocks, map[string]any{
				"type":      "image_url",
				"image_url": map[string]any{"url": uri},
			})
		}
		content = blocks
	}
	body := map[string]any{
		"model":    upstreamModel,
		"messages": []any{map[string]any{"role": "user", "content": content}},
		"stream":   false,
	}
	if len(p.GenerationConfig) > 0 {
		body["generationConfig"] = p.GenerationConfig
	}
	if p.N > 1 {
		body["n"] = p.N
	}
	if p.User != "" {
		body["user"] = p.User
	}
	return MarshalJSON(body)
}

var defaultSafeFetcher = NewSafeFetcher()

// DefaultFetcher 返回进程级共享的安全下载器。
func DefaultFetcher() Fetcher { return defaultSafeFetcher }

type rawImageRef struct {
	bytes []byte
	text  string
	isBin bool
}

type rawMediaForm struct {
	fields     map[string]string
	hasField   map[string]bool
	images     []rawImageRef
	hasMask    bool
	jsonObject *canonical.Value
	multipart  bool
}

func isMultipartContentType(contentType string) bool {
	if contentType == "" {
		return false
	}
	mt, _, err := mime.ParseMediaType(contentType)
	return err == nil && strings.EqualFold(mt, "multipart/form-data")
}

// parseRawMediaForm 只做本地解析与本地体积上限控制，绝不发起网络下载。
// 这样非法 n、mask、尺寸冲突等错误在任何外部 IO 之前就被拒绝。
func parseRawMediaForm(opts BuildOptions, imageFieldNames map[string]bool) (*rawMediaForm, *Error) {
	eff := opts.Config
	maxFileBytes := eff.MaxImageBytes
	maxTotalBytes := eff.MaxTotalBytes
	form := &rawMediaForm{
		fields:   map[string]string{},
		hasField: map[string]bool{},
	}

	if isMultipartContentType(opts.ContentType) {
		form.multipart = true
		_, params, err := mime.ParseMediaType(opts.ContentType)
		if err != nil || params["boundary"] == "" {
			return nil, NewError(http.StatusBadRequest, "invalid_multipart", StageClientValidation, "multipart Content-Type 缺少有效 boundary")
		}
		if int64(len(opts.RawBody)) > maxTotalBytes+(16<<20) {
			return nil, NewError(http.StatusRequestEntityTooLarge, "request_too_large", StageClientValidation, "multipart 请求体超过允许上限")
		}
		reader := multipart.NewReader(bytes.NewReader(opts.RawBody), params["boundary"])
		var totalBytes int64
		for {
			part, nextErr := reader.NextPart()
			if nextErr != nil {
				if errors.Is(nextErr, io.EOF) {
					break
				}
				return nil, NewError(http.StatusBadRequest, "invalid_multipart", StageClientValidation, "multipart 表单格式损坏")
			}
			name := part.FormName()
			if name == "" {
				_ = part.Close()
				continue
			}
			if name == "mask" {
				form.hasMask = true
			}
			if imageFieldNames[name] {
				// 同名 image、image[] 以及带文件名的图片 part 全部按出现顺序追加；
				// 非图片字段名的文本字段即使带 filename 也不当参考图（避免把 model 文本当图片）。
				data, readErr := readLimitedPart(part, maxFileBytes)
				_ = part.Close()
				if readErr != nil {
					if errors.Is(readErr, errPartTooLarge) {
						return nil, NewError(http.StatusBadRequest, "image_too_large", StageClientValidation, "单张参考图片超过大小上限（%d 字节）", maxFileBytes)
					}
					return nil, NewError(http.StatusBadRequest, "invalid_multipart", StageClientValidation, "读取图片字段 %s 失败", name)
				}
				if part.FileName() == "" && isImageURLish(string(data)) {
					// 无 filename 的 image 字段允许直接填写 URL / data URI / Base64 文本。
					form.images = append(form.images, rawImageRef{text: strings.TrimSpace(string(data))})
					continue
				}
				totalBytes += int64(len(data))
				if totalBytes > maxTotalBytes {
					return nil, NewError(http.StatusBadRequest, "images_total_too_large", StageClientValidation, "参考图片总大小超过上限（%d 字节）", maxTotalBytes)
				}
				form.images = append(form.images, rawImageRef{bytes: data, isBin: true})
				continue
			}
			// 普通文本字段：限制 1 MiB（prompt）或 64 KiB（其余），多余字节直接丢弃不落盘。
			fieldLimit := int64(64 << 10)
			if name == "prompt" {
				fieldLimit = 1 << 20
			}
			data, readErr := readLimitedPart(part, fieldLimit)
			_ = part.Close()
			if readErr != nil {
				return nil, NewError(http.StatusBadRequest, "invalid_multipart", StageClientValidation, "读取表单字段 %s 失败或超长", name)
			}
			if !form.hasField[name] {
				form.fields[name] = string(data)
				form.hasField[name] = true
			}
		}
		return form, nil
	}

	if int64(len(opts.RawBody)) > maxTotalBytes*2 {
		return nil, NewError(http.StatusRequestEntityTooLarge, "request_too_large", StageClientValidation, "JSON 媒体请求体超过允许上限")
	}
	payload := opts.Payload
	if payload == nil {
		parsed, err := canonical.Parse(opts.RawBody)
		if err != nil || !parsed.IsObject() {
			return nil, NewError(http.StatusBadRequest, "invalid_json", StageClientValidation, "请求体必须是合法 JSON 对象")
		}
		payload = parsed
	}
	if !payload.IsObject() {
		return nil, NewError(http.StatusBadRequest, "invalid_json", StageClientValidation, "请求体必须是 JSON 对象")
	}
	form.jsonObject = payload
	for _, key := range payload.Obj.Keys() {
		val, _ := payload.Obj.Get(key)
		if key == "mask" && val != nil && !val.IsNull() && !(val.IsString() && strings.TrimSpace(val.Str) == "") {
			form.hasMask = true
		}
		if imageFieldNames[key] {
			refs, aerr := jsonImageRefs(val)
			if aerr != nil {
				return nil, NewError(http.StatusBadRequest, "invalid_image", StageClientValidation, "字段 %s 的图片格式无效：%s", key, aerr.Error())
			}
			form.images = append(form.images, refs...)
			continue
		}
		if val == nil || val.IsNull() {
			continue
		}
		if val.IsString() {
			form.fields[key] = val.Str
			form.hasField[key] = true
		} else if val.IsNumber() || val.IsBool() {
			form.fields[key] = val.Num
			if val.IsBool() {
				if val.Bool {
					form.fields[key] = "true"
				} else {
					form.fields[key] = "false"
				}
			}
			form.hasField[key] = true
		} else {
			// 非媒体适配的嵌套对象（如 extra 字段）不在这里悄悄吞掉关键语义：
			// 常见参数若给错类型（如 size 传对象）直接报参数错误。
			if isKnownScalarMediaField(key) {
				return nil, NewError(http.StatusBadRequest, "invalid_parameter", StageClientValidation, "字段 %s 类型无效", key)
			}
		}
	}
	return form, nil
}

var errPartTooLarge = errors.New("part too large")

func readLimitedPart(part *multipart.Part, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(part, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errPartTooLarge
	}
	return data, nil
}

func isImageURLish(text string) bool {
	t := strings.ToLower(strings.TrimSpace(text))
	return strings.HasPrefix(t, "http://") || strings.HasPrefix(t, "https://") || strings.HasPrefix(t, "data:")
}

func isKnownScalarMediaField(key string) bool {
	switch key {
	case "model", "prompt", "size", "quality", "response_format", "output_format", "background",
		"user", "seconds", "duration", "aspect_ratio", "resolution", "n":
		return true
	default:
		return false
	}
}

func jsonImageRefs(val *canonical.Value) ([]rawImageRef, error) {
	if val == nil || val.IsNull() {
		return nil, nil
	}
	if val.IsArray() {
		var out []rawImageRef
		for _, item := range val.Items() {
			refs, err := jsonImageRefs(item)
			if err != nil {
				return nil, err
			}
			out = append(out, refs...)
		}
		return out, nil
	}
	if val.IsString() {
		return []rawImageRef{{text: strings.TrimSpace(val.Str)}}, nil
	}
	if val.IsObject() {
		for _, key := range []string{"url", "b64_json", "image_url", "image"} {
			if child, ok := val.LookupOK(key); ok && child != nil && !child.IsNull() {
				if child.IsString() {
					return []rawImageRef{{text: strings.TrimSpace(child.Str)}}, nil
				}
				if key == "image_url" {
					return jsonImageRefs(child)
				}
			}
		}
		return nil, errors.New("图片对象必须包含 url / b64_json / image_url")
	}
	return nil, errors.New("图片必须是字符串、对象或数组")
}

// materializeImages 在全部本地参数校验通过后执行：验证魔数/大小并转成规范 data URI；
// 远程 URL 通过 SafeFetcher 受控获取（SSRF 防护、不携带任何凭据、验证真实内容）。
func materializeImages(ctx context.Context, refs []rawImageRef, eff EffectiveConfig, baseURL string, fetcher Fetcher) ([]string, *Error) {
	if fetcher == nil {
		fetcher = DefaultFetcher()
	}
	policy := FetchPolicyFor(eff, baseURL, FetchImage)
	policy.MaxBytes = eff.MaxImageBytes
	out := make([]string, 0, len(refs))
	var totalDecoded int64
	for _, ref := range refs {
		var data []byte
		if ref.isBin {
			data = ref.bytes
		} else {
			text := strings.TrimSpace(ref.text)
			if text == "" {
				return nil, NewError(http.StatusBadRequest, "invalid_image", StageClientValidation, "参考图片内容为空")
			}
			switch {
			case strings.HasPrefix(strings.ToLower(text), "data:"):
				decoded, derr := decodeImageDataURI(text, eff.MaxImageBytes)
				if derr != nil {
					return nil, derr
				}
				data = decoded
			case strings.HasPrefix(strings.ToLower(text), "http://") || strings.HasPrefix(strings.ToLower(text), "https://"):
				if _, err := url.ParseRequestURI(text); err != nil {
					return nil, NewError(http.StatusBadRequest, "invalid_image_url", StageClientValidation, "参考图片 URL 格式无效")
				}
				media, ferr := fetcher.Fetch(ctx, text, policy, FetchImage)
				if ferr != nil {
					// 输入 URL 被安全策略拒绝时保留明确原因（不泄露完整签名 URL）。
					if ferr.Stage == StageMediaDownload || ferr.Stage == StageClientValidation {
						return nil, NewError(ferr.Status, ferr.Code, ferr.Stage, "参考图片获取失败：%s", ferr.Message)
					}
					return nil, NewError(http.StatusBadRequest, "invalid_image_url", StageClientValidation, "参考图片获取失败：%s", ferr.Message)
				}
				data = media.Bytes
			default:
				decoded, derr := decodeBareImageBase64(text, eff.MaxImageBytes)
				if derr != nil {
					return nil, derr
				}
				data = decoded
			}
		}
		mimeType := SniffImageMIME(data)
		if mimeType == "" {
			return nil, NewError(http.StatusBadRequest, "unsupported_image_type", StageClientValidation, "参考图片必须是真实的 PNG、JPEG、WebP 或 GIF 内容（根据文件魔数判断，不信任扩展名）")
		}
		totalDecoded += int64(len(data))
		if totalDecoded > eff.MaxTotalBytes {
			return nil, NewError(http.StatusBadRequest, "images_total_too_large", StageClientValidation, "参考图片解码后总大小超过上限（%d 字节）", eff.MaxTotalBytes)
		}
		out = append(out, "data:"+mimeType+";base64,"+base64.StdEncoding.EncodeToString(data))
	}
	return out, nil
}

func decodeImageDataURI(raw string, maxBytes int64) ([]byte, *Error) {
	header, payload, ok := strings.Cut(raw, ",")
	if !ok {
		return nil, NewError(http.StatusBadRequest, "invalid_image_data_uri", StageClientValidation, "图片 data URI 缺少逗号分隔的数据部分")
	}
	headerLower := strings.ToLower(strings.TrimSpace(header))
	if !strings.HasPrefix(headerLower, "data:image/") || !strings.HasSuffix(headerLower, ";base64") {
		return nil, NewError(http.StatusBadRequest, "invalid_image_data_uri", StageClientValidation, "图片 data URI 仅支持 data:image/...;base64,... 格式")
	}
	return decodeBase64WithLimit(payload, maxBytes)
}

func decodeBareImageBase64(raw string, maxBytes int64) ([]byte, *Error) {
	return decodeBase64WithLimit(raw, maxBytes)
}

func decodeBase64WithLimit(b64 string, maxBytes int64) ([]byte, *Error) {
	clean := strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' {
			return -1
		}
		return r
	}, strings.TrimSpace(b64))
	if clean == "" {
		return nil, NewError(http.StatusBadRequest, "invalid_base64", StageClientValidation, "Base64 内容为空")
	}
	// 解码前先按字符长度估算上限，避免超大字符串先分配大内存。
	if int64(len(clean))*3/4 > maxBytes+2 {
		return nil, NewError(http.StatusBadRequest, "image_too_large", StageClientValidation, "Base64 图片超过单张大小上限（%d 字节）", maxBytes)
	}
	data, err := base64.StdEncoding.DecodeString(clean)
	if err != nil {
		data, err = base64.RawStdEncoding.DecodeString(clean)
	}
	if err != nil || len(data) == 0 {
		return nil, NewError(http.StatusBadRequest, "invalid_base64", StageClientValidation, "图片 Base64 编码无效")
	}
	if int64(len(data)) > maxBytes {
		return nil, NewError(http.StatusBadRequest, "image_too_large", StageClientValidation, "图片超过单张大小上限（%d 字节）", maxBytes)
	}
	return data, nil
}

func parseIntParam(raw string, field string) (int, *Error) {
	text := strings.TrimSpace(raw)
	if text == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(text)
	if err != nil {
		return 0, NewError(http.StatusBadRequest, "invalid_parameter", StageClientValidation, "参数 %s 必须是整数（实得 %q）", field, text)
	}
	return n, nil
}
