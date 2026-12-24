package mediaadapter

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	_ "image/gif" // 注册 GIF 解码器以便输出 png/jpeg 时可转码
	"image/jpeg"
	"image/png"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// ParseImageResponse 从 Chat Completions（或带图片字段的兼容）JSON 响应中提取真实图片结果。
//
// 解析器参数：ParserAuto / ParserGeneric / ParserFlow（目前规则一致，保留参数便于后续按预设扩展）。
// 绝不读取 reasoning_content；绝不把错误对象里的链接当结果；对裸 URL 要求独立成行且像图片地址，
// 对 Markdown ![...](...) 与结构化图片字段则不要求 URL 带扩展名（兼容签名 URL）。
func ParseImageResponse(body []byte, parser string) ([]MediaItem, *Error) {
	root, uerr := parseUpstreamJSON(body)
	if uerr != nil {
		return nil, uerr
	}

	// 1) 标准 Images 兼容 data 数组（上游本身提供结构化 url / b64_json 时直接采纳）。
	if dataArr, ok := root["data"].([]any); ok && len(dataArr) > 0 {
		items := make([]MediaItem, 0, len(dataArr))
		for _, entry := range dataArr {
			m, ok := entry.(map[string]any)
			if !ok {
				continue
			}
			item, ok := imageItemFromObject(m)
			if ok {
				items = append(items, item)
			}
		}
		if len(items) > 0 {
			return items, nil
		}
	}

	// 2) 顶层明确图片数组（Flow2API 多图时提供 urls；优先使用它避免与 content 里的重复 Markdown 双算）。
	for _, key := range []string{"images", "image_urls", "urls"} {
		if arr, ok := root[key].([]any); ok && len(arr) > 0 {
			items := make([]MediaItem, 0, len(arr))
			for _, entry := range arr {
				if item, ok := imageItemFromAny(entry); ok {
					items = append(items, item)
				}
			}
			if len(items) > 0 {
				return items, nil
			}
		}
	}

	// 3) choices 中的结构化图片块或文本中的 Markdown / data URI / 独立图片 URL。
	var items []MediaItem
	if choices, ok := root["choices"].([]any); ok {
		for _, c := range choices {
			cm, ok := c.(map[string]any)
			if !ok {
				continue
			}
			msg, ok := cm["message"].(map[string]any)
			if !ok {
				continue
			}
			// 只看 message 的 images 数组与 content；reasoning_content 一律忽略。
			messageStructured := false
			for _, key := range []string{"images", "image_urls"} {
				if arr, ok := msg[key].([]any); ok && len(arr) > 0 {
					before := len(items)
					for _, entry := range arr {
						if item, ok := imageItemFromAny(entry); ok {
							items = append(items, item)
						}
					}
					if len(items) > before {
						messageStructured = true
					}
				}
			}
			if messageStructured {
				continue
			}
			switch content := msg["content"].(type) {
			case string:
				items = append(items, parseImageText(content)...)
			case []any:
				for _, block := range content {
					bm, ok := block.(map[string]any)
					if !ok {
						continue
					}
					switch bm["type"] {
					case "image_url":
						if item, ok := imageItemFromAny(bm["image_url"]); ok {
							items = append(items, item)
						}
					case "image":
						if item, ok := imageItemFromAny(bm); ok {
							items = append(items, item)
						}
					case "text":
						if t, ok := bm["text"].(string); ok {
							items = append(items, parseImageText(t)...)
						}
					default:
						// 部分上游不给 type，但给 image_url 对象
						if _, has := bm["image_url"]; has {
							if item, ok := imageItemFromAny(bm["image_url"]); ok {
								items = append(items, item)
							}
						}
					}
				}
			}
		}
	}
	if len(items) > 0 {
		return items, nil
	}

	// 4) 顶层明确 url / image 字段兜底（Flow2API _enrich 或自定义网关的显式字段）。
	for _, key := range []string{"url", "image"} {
		if s, ok := root[key].(string); ok {
			if item, ok := imageItemFromString(strings.TrimSpace(s), true); ok {
				return []MediaItem{item}, nil
			}
		}
	}
	// 兼容顶层 detail（HTTP 200 但 FastAPI 返回错误对象）或纯文本拒绝说明。
	if detail, ok := root["detail"].(string); ok && strings.TrimSpace(detail) != "" {
		return nil, NewError(http.StatusBadGateway, "upstream_generation_failed", StageUpstreamGenerate, "上游未返回图片：%s", detail)
	}
	return nil, NewError(http.StatusBadGateway, "media_result_not_found", StageMediaParse, "上游返回成功状态但未包含可确认的图片结果（可能是纯文本说明或生成失败提示），未伪造成功响应")
}

func imageItemFromObject(m map[string]any) (MediaItem, bool) {
	if b64, ok := m["b64_json"].(string); ok && strings.TrimSpace(b64) != "" {
		return base64ImageItem(b64)
	}
	if u, ok := m["url"].(string); ok {
		return imageItemFromString(strings.TrimSpace(u), true)
	}
	if iu, ok := m["image_url"]; ok {
		if item, ok := imageItemFromAny(iu); ok {
			return item, true
		}
	}
	if src, ok := m["source"].(map[string]any); ok {
		if data, ok := src["data"].(string); ok {
			return base64ImageItem(data)
		}
	}
	return MediaItem{}, false
}

func imageItemFromAny(v any) (MediaItem, bool) {
	switch value := v.(type) {
	case string:
		return imageItemFromString(strings.TrimSpace(value), true)
	case map[string]any:
		if u, ok := value["url"].(string); ok {
			return imageItemFromString(strings.TrimSpace(u), true)
		}
		if iu, ok := value["image_url"]; ok {
			return imageItemFromAny(iu)
		}
		return imageItemFromObject(value)
	default:
		return MediaItem{}, false
	}
}

func imageItemFromString(raw string, explicit bool) (MediaItem, bool) {
	if strings.HasPrefix(strings.ToLower(raw), "data:image/") {
		return dataURIImageItem(raw)
	}
	if !validHTTPMediaURL(raw) {
		return MediaItem{}, false
	}
	if !explicit && !looksLikeStandaloneImageURL(raw) {
		return MediaItem{}, false
	}
	// 原样返回 URL 字符串，绝不经过 url.Parse().String() 重编码 query。
	return MediaItem{URL: raw}, true
}

func base64ImageItem(b64 string) (MediaItem, bool) {
	decoded, aerr := decodeBase64WithLimit(b64, 64<<20)
	if aerr != nil {
		return MediaItem{}, false
	}
	mimeType := SniffImageMIME(decoded)
	if mimeType == "" {
		return MediaItem{}, false
	}
	return MediaItem{Base64: base64.StdEncoding.EncodeToString(decoded), MIME: mimeType}, true
}

// MarshalJSON 输出不转义 HTML 字符（& < >）的紧凑 JSON，保持 URL query 中的 & 原样可见。
func MarshalJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

func dataURIImageItem(raw string) (MediaItem, bool) {
	_, payload, ok := strings.Cut(raw, ",")
	if !ok {
		return MediaItem{}, false
	}
	return base64ImageItem(payload)
}

var bareImageDataURIRe = regexp.MustCompile(`(?i)data:image/[a-z0-9.+-]+;base64,[a-z0-9+/=]+`)

func parseImageText(text string) []MediaItem {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	var items []MediaItem
	var consumed [][2]int

	// A) 精确扫描 Markdown 行内图片 ![alt](dest)，支持括号配平、\)、\< 与可选 title。
	// alt 窗口限制 4 KiB、候选数上限 512，防止畸形长文本触发 O(n^2) 扫描。
	for pos, candidates := 0, 0; pos < len(text) && candidates < 512; {
		rel := strings.Index(text[pos:], "![")
		if rel < 0 {
			break
		}
		start := pos + rel
		candidates++
		altWindowEnd := start + 2 + 4096
		if altWindowEnd > len(text) {
			altWindowEnd = len(text)
		}
		closeBracket := strings.IndexByte(text[start+2:altWindowEnd], ']')
		if closeBracket < 0 {
			pos = start + 2
			continue
		}
		afterAlt := start + 2 + closeBracket + 1
		// 跳过 alt 与 ( 之间的少量空白
		openIdx := afterAlt
		for openIdx < len(text) && (text[openIdx] == ' ' || text[openIdx] == '\t') {
			openIdx++
		}
		if openIdx >= len(text) || text[openIdx] != '(' {
			pos = start + 2
			continue
		}
		dest, endIdx, ok := scanMarkdownLinkDest(text, openIdx)
		if !ok {
			pos = openIdx + 1
			continue
		}
		consumed = append(consumed, [2]int{start, endIdx})
		uri := extractMarkdownDestURL(dest)
		if item, ok := imageItemFromString(uri, true); ok {
			items = append(items, item)
		}
		pos = endIdx
	}

	// B) 未被 Markdown 覆盖的裸 data:image/...;base64,...。
	for _, loc := range bareImageDataURIRe.FindAllStringIndex(text, -1) {
		if insideSpans(loc[0], consumed) {
			continue
		}
		if item, ok := dataURIImageItem(text[loc[0]:loc[1]]); ok {
			items = append(items, item)
		}
	}
	if len(items) > 0 {
		return items
	}

	// C) 独立的有效图片 URL：整行就是一个 http(s) URL 且具备图片路径特征（帮助文档链接不满足）。
	lines := strings.Split(text, "\n")
	var urlItems []MediaItem
	nonURLProseLines := 0
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if len(strings.Fields(trimmed)) == 1 && (strings.HasPrefix(trimmed, "https://") || strings.HasPrefix(trimmed, "http://")) && looksLikeStandaloneImageURL(trimmed) {
			if item, ok := imageItemFromString(trimmed, false); ok {
				urlItems = append(urlItems, item)
			}
		} else {
			nonURLProseLines++
		}
	}
	// 限制“整段基本都是独立图片 URL 行”才采纳，避免把一大段说明里单独成行的一个帮助链接当图片。
	if len(urlItems) > 0 && len(urlItems) <= 4 && nonURLProseLines <= 1 {
		return urlItems
	}
	return nil
}

func insideSpans(pos int, spans [][2]int) bool {
	for _, s := range spans {
		if pos >= s[0] && pos < s[1] {
			return true
		}
	}
	return false
}

func scanMarkdownLinkDest(text string, openParen int) (string, int, bool) {
	depth := 1
	var b strings.Builder
	for i := openParen + 1; i < len(text); i++ {
		ch := text[i]
		if ch == '\\' && i+1 < len(text) {
			next := text[i+1]
			if next == '(' || next == ')' || next == '\\' {
				b.WriteByte(next)
				i++
				continue
			}
		}
		if ch == '\n' || ch == '\r' {
			return "", 0, false
		}
		switch ch {
		case '(':
			depth++
			b.WriteByte(ch)
		case ')':
			depth--
			if depth == 0 {
				return b.String(), i + 1, true
			}
			b.WriteByte(ch)
		default:
			b.WriteByte(ch)
		}
		if b.Len() > 32<<20 {
			return "", 0, false
		}
	}
	return "", 0, false
}

func extractMarkdownDestURL(inner string) string {
	s := strings.TrimSpace(inner)
	if strings.HasPrefix(s, "<") {
		if closeIdx := strings.IndexByte(s, '>'); closeIdx > 0 {
			return s[1:closeIdx]
		}
		return s
	}
	// 去掉可选 title（如 `url "title"`）；只在空白后紧跟成对引号时视为 title，避免误伤 query。
	fields := strings.Fields(s)
	if len(fields) > 1 {
		last := fields[len(fields)-1]
		if len(last) >= 2 {
			q := last[0]
			if (q == '"' || q == '\'') && last[len(last)-1] == q {
				idx := strings.LastIndex(s, last)
				if idx > 0 {
					return strings.TrimSpace(s[:idx])
				}
			}
		}
	}
	return s
}

// RenderImageResponse 把解析出的 MediaItem 渲染为标准 OpenAI Images API JSON。
//
// 返回 JSON 字节、媒体下载总耗时（毫秒）和错误。
func RenderImageResponse(
	ctx context.Context,
	items []MediaItem,
	responseFormat string,
	outputFormat string,
	fetcher Fetcher,
	policy FetchPolicy,
	created int64,
) ([]byte, int64, *Error) {
	if len(items) == 0 {
		return nil, 0, NewError(http.StatusBadGateway, "media_result_not_found", StageMediaParse, "没有可输出的图片结果")
	}
	format := strings.ToLower(strings.TrimSpace(responseFormat))
	if format == "" {
		format = "url"
	}
	outFormat := strings.ToLower(strings.TrimSpace(outputFormat))
	if outFormat == "jpg" {
		outFormat = "jpeg"
	}
	if fetcher == nil {
		fetcher = DefaultFetcher()
	}
	if created <= 0 {
		created = time.Now().Unix()
	}

	type dataEntry struct {
		URL     string `json:"url,omitempty"`
		B64JSON string `json:"b64_json,omitempty"`
	}
	type imagesEnvelope struct {
		Created int64       `json:"created"`
		Data    []dataEntry `json:"data"`
	}
	out := imagesEnvelope{Created: created, Data: make([]dataEntry, 0, len(items))}
	var downloadMS int64

	for _, item := range items {
		switch format {
		case "url":
			if item.URL == "" {
				return nil, downloadMS, NewError(http.StatusBadRequest, "unsupported_response_format", StageResponseFormat,
					"上游仅返回 Base64 图片，AMKR 未启用公开媒体存储，不能把 data URI 伪装成远程 URL；请改用 response_format=b64_json")
			}
			out.Data = append(out.Data, dataEntry{URL: item.URL})
		case "b64_json":
			var rawBytes []byte
			if item.Base64 != "" {
				decoded, derr := decodeBase64WithLimit(item.Base64, 64<<20)
				if derr != nil {
					return nil, downloadMS, NewError(http.StatusBadGateway, "media_parse_failed", StageMediaParse, "上游返回的图片 Base64 无法解码")
				}
				rawBytes = decoded
			} else {
				started := time.Now()
				media, ferr := fetcher.Fetch(ctx, item.URL, policy, FetchImage)
				downloadMS += time.Since(started).Milliseconds()
				if ferr != nil {
					// 本地下载失败不归咎于上游生成或密钥本身：返回独立阶段与清晰错误。
					return nil, downloadMS, &Error{
						Status: http.StatusBadGateway, Code: "media_download_failed", Stage: StageMediaDownload,
						Message:        SanitizeMessage("图片已生成，但下载媒体内容以转换 b64_json 失败：" + ferr.Message),
						UpstreamStatus: 200, SentUpstream: true,
					}
				}
				rawBytes = media.Bytes
			}
			b64 := item.Base64
			if outFormat != "" {
				converted, cerr := transcodeImageIfNeeded(rawBytes, outFormat)
				if cerr != nil {
					return nil, downloadMS, cerr
				}
				b64 = base64.StdEncoding.EncodeToString(converted)
			} else if b64 == "" {
				b64 = base64.StdEncoding.EncodeToString(rawBytes)
			}
			out.Data = append(out.Data, dataEntry{B64JSON: b64})
		default:
			return nil, downloadMS, NewError(http.StatusBadRequest, "invalid_parameter", StageClientValidation, "response_format 仅支持 url 或 b64_json")
		}
	}
	body, err := MarshalJSON(out)
	if err != nil {
		return nil, downloadMS, NewError(http.StatusInternalServerError, "internal_error", StageMediaParse, "构造 Images 响应失败")
	}
	return body, downloadMS, nil
}

func transcodeImageIfNeeded(data []byte, target string) ([]byte, *Error) {
	currentMIME := SniffImageMIME(data)
	if (target == "png" && currentMIME == "image/png") || (target == "jpeg" && currentMIME == "image/jpeg") {
		return data, nil
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, NewError(http.StatusBadGateway, "output_format_unsupported", StageResponseFormat,
			"源图片编码不支持本地转换为 %s（源格式 %s）；请省略 output_format 或改用 b64_json 原格式", target, currentMIME)
	}
	var outBytes bytes.Buffer
	if target == "png" {
		if err := png.Encode(&outBytes, img); err != nil {
			return nil, NewError(http.StatusBadGateway, "output_format_failed", StageResponseFormat, "PNG 编码失败")
		}
		return outBytes.Bytes(), nil
	}
	if target == "jpeg" {
		if err := jpeg.Encode(&outBytes, img, &jpeg.Options{Quality: 95}); err != nil {
			return nil, NewError(http.StatusBadGateway, "output_format_failed", StageResponseFormat, "JPEG 编码失败")
		}
		return outBytes.Bytes(), nil
	}
	return nil, NewError(http.StatusBadRequest, "unsupported_output_format", StageCapability, "不支持的目标输出格式 %s", target)
}
