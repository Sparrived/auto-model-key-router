package mediaadapter

import (
	"encoding/base64"
	"html"
	"net/http"
	"regexp"
	"strings"
)

var (
	bareVideoDataURIRe = regexp.MustCompile(`(?i)data:video/(?:mp4|webm|quicktime);base64,[a-z0-9+/=]+`)
)

// ParseVideoResponse 从 Chat 响应中提取视频媒体地址或视频 data URI。
//
// 支持 <video src='...'> / <video src="...">（含 HTML 代码块包裹）、<source src="...">、
// 结构化 video_url / video / videos 字段、独立视频 URL 行以及 data:video/...;base64,...。
// 只提取 src 属性文本，绝不执行或回传上游 HTML/JS，也从不把整段 HTML 当结果返回。
func ParseVideoResponse(body []byte, parser string, baseURL string) ([]MediaItem, *Error) {
	root, uerr := parseUpstreamJSON(body)
	if uerr != nil {
		return nil, uerr
	}

	// 1) 顶层明确视频数组 / data 数组。
	for _, key := range []string{"videos", "video_urls", "data"} {
		if arr, ok := root[key].([]any); ok && len(arr) > 0 {
			items := make([]MediaItem, 0, len(arr))
			for _, entry := range arr {
				if item, ok := videoItemFromAny(entry, baseURL); ok {
					items = append(items, item)
				}
			}
			if len(items) > 0 {
				return items, nil
			}
		}
	}

	// 2) 顶层明确单视频字段。
	for _, key := range []string{"video_url", "video", "url"} {
		if item, ok := videoItemFromAny(root[key], baseURL); ok {
			return []MediaItem{item}, nil
		}
	}

	// 3) choices message 结构化字段与 content 文本。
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
			if item, ok := videoItemFromAny(msg["video_url"], baseURL); ok {
				items = append(items, item)
			}
			switch content := msg["content"].(type) {
			case string:
				items = append(items, parseVideoText(content, baseURL)...)
			case []any:
				for _, block := range content {
					bm, ok := block.(map[string]any)
					if !ok {
						continue
					}
					switch bm["type"] {
					case "video_url":
						if item, ok := videoItemFromAny(bm["video_url"], baseURL); ok {
							items = append(items, item)
						}
					case "video":
						if item, ok := videoItemFromAny(bm, baseURL); ok {
							items = append(items, item)
						}
					case "text":
						if t, ok := bm["text"].(string); ok {
							items = append(items, parseVideoText(t, baseURL)...)
						}
					}
				}
			}
		}
	}
	items = dedupeVideoItems(items)
	if len(items) > 0 {
		return items, nil
	}
	if detail, ok := root["detail"].(string); ok && strings.TrimSpace(detail) != "" {
		return nil, NewError(http.StatusBadGateway, "upstream_generation_failed", StageUpstreamGenerate, "上游未返回视频：%s", detail)
	}
	return nil, NewError(http.StatusBadGateway, "media_result_not_found", StageMediaParse, "上游返回成功状态但未包含有效视频地址；未伪造成功响应，也未回传上游原始 HTML")
}

func videoItemFromAny(v any, baseURL string) (MediaItem, bool) {
	switch value := v.(type) {
	case string:
		return videoItemFromString(strings.TrimSpace(value), true, baseURL)
	case map[string]any:
		if u, ok := value["url"].(string); ok {
			return videoItemFromString(strings.TrimSpace(u), true, baseURL)
		}
		if u, ok := value["src"].(string); ok {
			return videoItemFromString(strings.TrimSpace(u), true, baseURL)
		}
		if b64, ok := value["b64_json"].(string); ok {
			return base64VideoItem(b64)
		}
	}
	return MediaItem{}, false
}

func videoItemFromString(raw string, explicit bool, baseURL string) (MediaItem, bool) {
	if raw == "" {
		return MediaItem{}, false
	}
	lower := strings.ToLower(raw)
	if strings.HasPrefix(lower, "data:video/") {
		_, payload, ok := strings.Cut(raw, ",")
		if !ok {
			return MediaItem{}, false
		}
		return base64VideoItem(payload)
	}
	if strings.HasPrefix(raw, "/") && !strings.HasPrefix(raw, "//") && baseURL != "" {
		if origin, err := OriginOf(baseURL); err == nil {
			raw = origin + raw
		}
	}
	if !validHTTPMediaURL(raw) {
		return MediaItem{}, false
	}
	if !explicit && !looksLikeStandaloneVideoURL(raw) {
		return MediaItem{}, false
	}
	return MediaItem{URL: raw}, true
}

func base64VideoItem(b64 string) (MediaItem, bool) {
	data, aerr := decodeBase64WithLimit(b64, 512<<20)
	if aerr != nil {
		return MediaItem{}, false
	}
	mimeType := SniffVideoMIME(data)
	if mimeType == "" {
		return MediaItem{}, false
	}
	return MediaItem{Base64: base64.StdEncoding.EncodeToString(data), MIME: mimeType}, true
}

func parseVideoText(text string, baseURL string) []MediaItem {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	var items []MediaItem

	// <video src> 优先，再补不在其中的 <source src>（按文档出现顺序，去重）。
	videoTags := scanHTMLTagStrings(text, "video")
	sourceTags := scanHTMLTagStrings(text, "source")
	seen := map[string]bool{}
	addTagSrc := func(tag string) {
		rawSrc := htmlAttribute(tag, "src")
		if rawSrc == "" {
			return
		}
		rawSrc = html.UnescapeString(strings.TrimSpace(rawSrc))
		item, ok := videoItemFromString(rawSrc, true, baseURL)
		if !ok {
			return
		}
		key := item.URL
		if item.Base64 != "" {
			key = "b64:" + item.MIME + ":" + item.Base64[:minInt(64, len(item.Base64))]
		}
		if seen[key] {
			return
		}
		seen[key] = true
		items = append(items, item)
	}
	for _, tag := range videoTags {
		addTagSrc(tag)
	}
	for _, tag := range sourceTags {
		addTagSrc(tag)
	}
	if len(items) > 0 {
		return items
	}

	// data:video/...;base64,...
	for _, m := range bareVideoDataURIRe.FindAllString(text, -1) {
		if item, ok := videoItemFromString(m, true, baseURL); ok {
			items = append(items, item)
		}
	}
	if len(items) > 0 {
		return dedupeVideoItems(items)
	}

	// 独立视频 URL 行（不在自然语言句子里匹配任意链接）。
	lines := strings.Split(text, "\n")
	var urlItems []MediaItem
	nonURL := 0
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		trimmed = strings.TrimPrefix(strings.TrimSuffix(trimmed, ">"), "<")
		if len(strings.Fields(trimmed)) == 1 && (strings.HasPrefix(trimmed, "https://") || strings.HasPrefix(trimmed, "http://")) && looksLikeStandaloneVideoURL(trimmed) {
			if item, ok := videoItemFromString(trimmed, false, baseURL); ok {
				urlItems = append(urlItems, item)
			}
		} else {
			nonURL++
		}
	}
	if len(urlItems) > 0 && len(urlItems) <= 4 && nonURL <= 1 {
		return urlItems
	}
	return nil
}

func dedupeVideoItems(items []MediaItem) []MediaItem {
	seen := map[string]bool{}
	out := make([]MediaItem, 0, len(items))
	for _, it := range items {
		k := it.URL
		if k == "" {
			k = "b64:" + it.MIME + ":" + it.Base64
		}
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, it)
	}
	return out
}

// scanHTMLTagStrings 提取形如 <tag ...> 的完整标签片段；引号内的 '>' 不会提前结束标签。
func scanHTMLTagStrings(text, tagName string) []string {
	lower := strings.ToLower(text)
	needle := "<" + strings.ToLower(tagName)
	var tags []string
	pos := 0
	for len(tags) < 64 {
		rel := strings.Index(lower[pos:], needle)
		if rel < 0 {
			break
		}
		start := pos + rel
		afterName := start + len(needle)
		// 确保标签名边界：<video 后必须是空白、> 或 />，不能是 <videojs。
		if afterName < len(text) {
			c := text[afterName]
			if c != ' ' && c != '\t' && c != '\r' && c != '\n' && c != '>' && c != '/' {
				pos = afterName
				continue
			}
		}
		end := findTagEnd(text, afterName)
		if end < 0 {
			break
		}
		if end-start <= 32<<10 {
			tags = append(tags, text[start:end+1])
		}
		pos = end + 1
	}
	return tags
}

func findTagEnd(text string, from int) int {
	var quote byte
	limit := len(text)
	if from+32<<10 < limit {
		limit = from + 32<<10
	}
	for i := from; i < limit; i++ {
		c := text[i]
		if quote != 0 {
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			quote = c
			continue
		}
		if c == '>' {
			return i
		}
	}
	return -1
}

// htmlAttribute 从单个标签中按属性名解析值（支持单引号、双引号和无引号属性），不执行任何内容。
func htmlAttribute(tag, wanted string) string {
	// 跳过 "<tag"
	nameEnd := 1
	for nameEnd < len(tag) && tag[nameEnd] != ' ' && tag[nameEnd] != '\t' && tag[nameEnd] != '\n' && tag[nameEnd] != '\r' && tag[nameEnd] != '>' {
		nameEnd++
	}
	i := nameEnd
	for i < len(tag) {
		for i < len(tag) && (tag[i] == ' ' || tag[i] == '\t' || tag[i] == '\n' || tag[i] == '\r' || tag[i] == '/') {
			i++
		}
		if i >= len(tag) || tag[i] == '>' {
			break
		}
		nameStart := i
		for i < len(tag) && tag[i] != ' ' && tag[i] != '\t' && tag[i] != '\n' && tag[i] != '\r' && tag[i] != '=' && tag[i] != '>' && tag[i] != '/' {
			i++
		}
		if i == nameStart {
			i++
			continue
		}
		attrName := strings.ToLower(tag[nameStart:i])
		for i < len(tag) && (tag[i] == ' ' || tag[i] == '\t' || tag[i] == '\n' || tag[i] == '\r') {
			i++
		}
		value := ""
		if i < len(tag) && tag[i] == '=' {
			i++
			for i < len(tag) && (tag[i] == ' ' || tag[i] == '\t' || tag[i] == '\n' || tag[i] == '\r') {
				i++
			}
			if i < len(tag) && (tag[i] == '"' || tag[i] == '\'') {
				q := tag[i]
				i++
				valStart := i
				for i < len(tag) && tag[i] != q {
					i++
				}
				value = tag[valStart:i]
				if i < len(tag) {
					i++
				}
			} else {
				valStart := i
				for i < len(tag) && tag[i] != ' ' && tag[i] != '\t' && tag[i] != '\n' && tag[i] != '\r' && tag[i] != '>' {
					i++
				}
				value = tag[valStart:i]
			}
		}
		if attrName == strings.ToLower(wanted) {
			return value
		}
	}
	return ""
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
