package mediaadapter

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sparrived/auto-model-key-router/internal/canonical"
)

type fakeFetcher struct {
	calls       []string
	byURL       map[string][]byte
	defaultData []byte
	err         *Error
}

func (f *fakeFetcher) Fetch(ctx context.Context, rawURL string, policy FetchPolicy, kind FetchKind) (*FetchedMedia, *Error) {
	f.calls = append(f.calls, rawURL)
	if f.err != nil {
		return nil, f.err
	}
	data := f.defaultData
	if by, ok := f.byURL[rawURL]; ok {
		data = by
	}
	mimeType := SniffImageMIME(data)
	if kind == FetchVideo {
		mimeType = SniffVideoMIME(data)
	}
	if mimeType == "" {
		return nil, NewError(http.StatusBadGateway, "unsupported_media_type", StageMediaDownload, "非媒体内容")
	}
	return &FetchedMedia{Bytes: data, MIME: mimeType}, nil
}

func strPtr(s string) *string { return &s }

func makePNG(t *testing.T, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	for y := 0; y < 4; y++ {
		for x := 0; x < 4; x++ {
			img.Set(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func imageDataURIFromBytes(b []byte, mime string) string {
	return "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(b)
}

func TestMediaAdapterConfigInheritanceAndExplicitNative(t *testing.T) {
	provCfg, err := ParseConfig(mustCanonical(t, `{"image_generation":"chat_completions","image_edit":"chat_completions","video_generation":"chat_completions","profile":"flow","allowed_media_origins":["http://10.0.0.8:8000"]}`))
	if err != nil {
		t.Fatal(err)
	}
	eff0, err := Resolve(provCfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if eff0.ImageEdit != ProtocolChatCompletions || eff0.ResponseParser != ParserFlow || eff0.MaxN != 4 {
		t.Fatalf("供应商继承失败: %+v", eff0)
	}

	// 显式 native 只取消该字段的继承，其余字段继续继承供应商。
	targetCfg, err := ParseConfig(mustCanonical(t, `{"image_edit":"native","allowed_media_origins":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	eff1, err := Resolve(provCfg, targetCfg)
	if err != nil {
		t.Fatal(err)
	}
	if eff1.ImageEdit != ProtocolNative || eff1.ImageGeneration != ProtocolChatCompletions {
		t.Fatalf("显式 native 覆盖语义错误: %+v", eff1)
	}
	if len(eff1.AllowedMediaOrigins) != 0 {
		t.Fatalf("显式空数组应清空继承的 allowed_media_origins: %v", eff1.AllowedMediaOrigins)
	}
	if eff1.ProtocolFor("chat/completions") != ProtocolNative || eff1.ProtocolFor("images/variations") != ProtocolNative {
		t.Fatal("非配置目标路径不得转换")
	}

	// MergeCanonical：null/空串清除字段恢复继承，"native" 保留，整块 null 清除。
	merged, err := MergeCanonical(mustCanonical(t, `{"image_edit":"chat_completions","profile":"flow"}`), mustCanonical(t, `{"image_edit":null}`))
	if err != nil {
		t.Fatal(err)
	}
	mc, err := ParseConfig(merged)
	if err != nil {
		t.Fatal(err)
	}
	if mc.ImageEdit != nil || mc.Profile == nil || *mc.Profile != ProfileFlow {
		t.Fatalf("字段 null 应只删除该字段: %+v", mc)
	}
	cleared, err := MergeCanonical(merged, canonicalNull())
	if err != nil || cleared != nil {
		t.Fatalf("整块 null 应清空 media_adapter: %v %v", cleared, err)
	}

	invalidCases := []string{
		`{"image_edit":"chat"}`,
		`{"profile":"flow2"}`,
		`{"unknown_field":true}`,
		`{"task_ttl_seconds":300,"result_ttl_seconds":600}`,
		`{"max_image_bytes":5000,"max_total_bytes":2000}`,
		`{"allowed_media_origins":["http://127.0.0.1:8000/private"]}`,
		`{"allowed_media_origins":["http://user:pass@127.0.0.1:8000"]}`,
		`{"max_n":0}`,
		`{"max_n":1.5}`,
	}
	for _, tc := range invalidCases {
		if _, err := ParseConfig(mustCanonical(t, tc)); err == nil {
			t.Fatalf("非法配置应被拒绝: %s", tc)
		}
	}

	// 无 media_adapter 或全空时，系统默认完全 native。
	emptyEff, err := Resolve(nil, &Config{})
	if err != nil || emptyEff.ImageGeneration != ProtocolNative || emptyEff.ImageEdit != ProtocolNative || emptyEff.VideoGeneration != ProtocolNative {
		t.Fatalf("系统默认必须为 native: %+v %v", emptyEff, err)
	}
}

func TestImageRequestMappingAndCapabilities(t *testing.T) {
	flowEff, _ := Resolve(&Config{Profile: strPtr("flow")}, nil)
	openaiEff, _ := Resolve(nil, nil)

	sizes := map[string]string{"1024x1024": "1:1", "1536x1024": "3:2", "1024x1536": "2:3", "1792x1024": "16:9"}
	for size, wantRatio := range sizes {
		prep, aerr := PrepareImageRequest(BuildOptions{
			Ctx: context.Background(), Config: flowEff, UpstreamModel: "nano-banana-3",
			InboundPath: "images/generations",
			Payload:     mustCanonical(t, fmt.Sprintf(`{"model":"alias","prompt":"一只黑猫","size":%q}`, size)),
		})
		if aerr != nil {
			t.Fatalf("size %s 失败: %v", size, aerr)
		}
		body, _ := prep.ChatBody("nano-banana-3")
		var chat map[string]any
		_ = json.Unmarshal(body, &chat)
		if chat["model"] != "nano-banana-3" || chat["stream"] != false {
			t.Fatalf("ChatBody model/stream 错误: %s", body)
		}
		msg := chat["messages"].([]any)[0].(map[string]any)
		if msg["content"] != "一只黑猫" {
			t.Fatalf("无参考图时 content 应为原始 prompt 字符串: %v", msg["content"])
		}
		ic := chat["generationConfig"].(map[string]any)["imageConfig"].(map[string]any)
		if ic["aspectRatio"] != wantRatio {
			t.Fatalf("size %s 映射宽高比 = %v，期望 %s", size, ic["aspectRatio"], wantRatio)
		}
		if _, hasImageSize := ic["imageSize"]; hasImageSize {
			t.Fatalf("普通 size 不得映射为 imageSize 放大档位: %v", ic)
		}
	}

	// 通用 profile 默认拒绝 n>1；Flow 支持 1..4；Flow 拒绝 n=5。
	if _, aerr := PrepareImageRequest(BuildOptions{
		Ctx: context.Background(), Config: openaiEff, UpstreamModel: "m", InboundPath: "images/generations",
		Payload: mustCanonical(t, `{"prompt":"cat","n":2}`),
	}); aerr == nil || aerr.Status != 400 {
		t.Fatalf("generic n=2 应 400，实得 %v", aerr)
	}
	prepN2, aerr := PrepareImageRequest(BuildOptions{
		Ctx: context.Background(), Config: flowEff, UpstreamModel: "nano-banana-3", InboundPath: "images/generations",
		Payload: mustCanonical(t, `{"prompt":"cat","n":2}`),
	})
	if aerr != nil {
		t.Fatalf("flow n=2 应支持: %v", aerr)
	}
	if b, _ := prepN2.ChatBody("nano-banana-3"); !strings.Contains(string(b), `"n":2`) {
		t.Fatalf("n=2 未写入 chat body: %s", b)
	}
	if _, aerr := PrepareImageRequest(BuildOptions{
		Ctx: context.Background(), Config: flowEff, UpstreamModel: "m", InboundPath: "images/generations",
		Payload: mustCanonical(t, `{"prompt":"cat","n":5}`),
	}); aerr == nil || aerr.Status != 400 {
		t.Fatal("flow n=5 应拒绝")
	}

	for _, badJSON := range []string{
		`{"prompt":"x","quality":"high"}`,
		`{"prompt":"x","background":"transparent"}`,
		`{"prompt":"x","output_format":"webp"}`,
		`{"prompt":"x","mask":"data:image/png;base64,AAAA"}`,
		`{"prompt":"x","size":"bad-size"}`,
	} {
		ff := &fakeFetcher{}
		if _, aerr := PrepareImageRequest(BuildOptions{
			Ctx: context.Background(), Fetcher: ff, Config: flowEff, UpstreamModel: "m", InboundPath: "images/generations",
			Payload: mustCanonical(t, badJSON),
		}); aerr == nil || aerr.Status != 400 {
			t.Fatalf("应 400 拒绝 %s: %v", badJSON, aerr)
		} else if len(ff.calls) != 0 {
			t.Fatalf("参数拒绝前不应访问外部 URL: %v", ff.calls)
		}
	}

	// 固定宽高比上游模型与 size 冲突：400；size 一致或未给 size 时正常。
	fixedPrep, aerr := PrepareImageRequest(BuildOptions{
		Ctx: context.Background(), Config: flowEff, UpstreamModel: "gemini-3.1-flash-image-square", InboundPath: "images/generations",
		Payload: mustCanonical(t, `{"prompt":"x","size":"1024x1024"}`),
	})
	if aerr != nil || fixedPrep == nil {
		t.Fatalf("固定比例一致应通过: %v", aerr)
	}
	if _, aerr := PrepareImageRequest(BuildOptions{
		Ctx: context.Background(), Config: flowEff, UpstreamModel: "gemini-3.1-flash-image-square", InboundPath: "images/generations",
		Payload: mustCanonical(t, `{"prompt":"x","size":"1536x1024"}`),
	}); aerr == nil || aerr.Code != "size_conflict" {
		t.Fatalf("固定比例冲突应返回 size_conflict: %v", aerr)
	}
}

func TestImageEditFormatsOrderAndMIMELimits(t *testing.T) {
	flowEff, _ := Resolve(&Config{Profile: strPtr("flow")}, nil)
	redPNG := makePNG(t, color.RGBA{R: 255, A: 255})
	bluePNG := makePNG(t, color.RGBA{B: 255, A: 255})
	thirdPNG := makePNG(t, color.RGBA{G: 200, A: 255})

	// JSON：URL + data URI + 裸 Base64 三种格式混合，顺序严格保持。
	ff := &fakeFetcher{byURL: map[string][]byte{"https://img.example.test/1.png": redPNG}}
	prep, aerr := PrepareImageRequest(BuildOptions{
		Ctx: context.Background(), Fetcher: ff, Config: flowEff, UpstreamModel: "nano-banana-3",
		BaseURL: "https://upstream.example.test", InboundPath: "images/edits",
		Payload: mustCanonical(t, fmt.Sprintf(`{
			"model":"flow-banana-3",
			"image":[
				"https://img.example.test/1.png",
				%q,
				%q
			],
			"prompt":"把橙色圆形修改为橘猫头像"
		}`, imageDataURIFromBytes(bluePNG, "image/png"), base64.StdEncoding.EncodeToString(thirdPNG))),
	})
	if aerr != nil {
		t.Fatalf("JSON 多格式图片编辑失败: %v", aerr)
	}
	wantBytes := [][]byte{redPNG, bluePNG, thirdPNG}
	if len(prep.Images) != 3 {
		t.Fatalf("参考图数量 = %d", len(prep.Images))
	}
	for i, uri := range prep.Images {
		_, b64, _ := strings.Cut(uri, ",")
		decoded, _ := base64.StdEncoding.DecodeString(b64)
		if !bytes.Equal(decoded, wantBytes[i]) {
			t.Fatalf("第 %d 张图片顺序或字节不一致", i)
		}
	}
	cb, _ := prep.ChatBody("nano-banana-3")
	var chat struct {
		Messages []struct {
			Content []map[string]any `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(cb, &chat); err != nil {
		t.Fatal(err)
	}
	blocks := chat.Messages[0].Content
	if len(blocks) != 4 || blocks[0]["type"] != "text" || blocks[0]["text"] != "把橙色圆形修改为橘猫头像" || blocks[1]["type"] != "image_url" {
		t.Fatalf("多模态 content 块结构错误: %s", cb)
	}

	// multipart：图片在 model 之前、混合 image / image[] / 重复 image，扩展名伪装测试。
	// 第一张是 PNG 字节但文件名 second.jpg 且声明 image/jpeg -> 仍应按真实内容识别为 image/png。
	body, ct := buildTestMultipart(t, []struct {
		name, filename, ctype string
		data                  []byte
	}{
		{"image", "a.png", "image/png", redPNG},
		{"prompt", "", "", []byte("中文编辑指令")},
		{"image[]", "b.jpg", "image/png", bluePNG}, // 声明 png 也无关紧要
		{"image", "c.jpg", "image/jpeg", redPNG},   // 伪装扩展名，但内容是 PNG -> 允许，MIME 用 sniff 结果
		{"model", "", "", []byte("alias")},
	})
	ff2 := &fakeFetcher{}
	mprep, aerr := PrepareImageRequest(BuildOptions{
		Ctx: context.Background(), Fetcher: ff2, Config: flowEff, UpstreamModel: "nano-banana-3",
		InboundPath: "images/edits", ContentType: ct, RawBody: body,
	})
	if aerr != nil {
		t.Fatalf("multipart 多图失败: %v", aerr)
	}
	if len(mprep.Images) != 3 || !strings.HasPrefix(mprep.Images[2], "data:image/png;base64,") || mprep.Prompt != "中文编辑指令" {
		t.Fatalf("multipart 顺序/MIME/中文 prompt 不符: len=%d prompt=%q", len(mprep.Images), mprep.Prompt)
	}

	// HTML 内容伪装成 image/png 必须拒绝。
	if _, aerr := PrepareImageRequest(BuildOptions{
		Ctx: context.Background(), Fetcher: ff2, Config: flowEff, UpstreamModel: "m", InboundPath: "images/edits",
		Payload: mustCanonical(t, `{"prompt":"x","image":"data:image/png;base64,PGh0bWw+PGJvZHk+aGVsbG88L2JvZHk+PC9odG1sPg=="}`),
	}); aerr == nil || aerr.Code != "unsupported_image_type" {
		t.Fatalf("HTML 伪装图片应拒绝: %v", aerr)
	}

	// 数量上限与 mask（multipart mask 文件也拒绝且不访问网络 URL）。
	smallCountCfg := &Config{Profile: strPtr("flow")}
	mc := 1
	smallCountCfg.MaxImages = &mc
	effCount, _ := Resolve(nil, smallCountCfg)
	if _, aerr := PrepareImageRequest(BuildOptions{
		Ctx: context.Background(), Config: effCount, UpstreamModel: "m", InboundPath: "images/edits",
		Payload: mustCanonical(t, fmt.Sprintf(`{"prompt":"x","image":[%q,%q]}`, imageDataURIFromBytes(redPNG, "image/png"), imageDataURIFromBytes(bluePNG, "image/png"))),
	}); aerr == nil || aerr.Code != "too_many_images" {
		t.Fatalf("图片数量超限应拒绝: %v", aerr)
	}

	maskBody, maskCT := buildTestMultipart(t, []struct {
		name, filename, ctype string
		data                  []byte
	}{
		{"mask", "mask.png", "image/png", redPNG},
		{"image", "in.png", "image/png", redPNG},
		{"model", "", "", []byte("alias")},
		{"prompt", "", "", []byte("edit")},
	})
	ffMask := &fakeFetcher{}
	if _, aerr := PrepareImageRequest(BuildOptions{
		Ctx: context.Background(), Fetcher: ffMask, Config: flowEff, UpstreamModel: "m",
		InboundPath: "images/edits", ContentType: maskCT, RawBody: maskBody,
	}); aerr == nil || aerr.Code != "unsupported_parameter" {
		t.Fatalf("multipart mask 应明确拒绝: %v", aerr)
	}

	// 非法 JSON / 畸形 multipart 不 panic。
	for _, bad := range []BuildOptions{
		{Config: flowEff, InboundPath: "images/edits", RawBody: []byte(`{"prompt":`), Payload: mustCanonicalOrNil(`{"prompt":`)},
		{Config: flowEff, InboundPath: "images/edits", ContentType: "multipart/form-data; boundary=xx", RawBody: []byte("--xx\r\nbroken")},
	} {
		if _, aerr := PrepareImageRequest(bad); aerr == nil {
			t.Fatal("畸形请求应返回错误")
		}
	}
}

func TestImageResponseParsingAndRendering(t *testing.T) {
	signed := "https://cdn.example.test/a%28b%29.png?X-Amz-Signature=AbC%2B123%3D&x=(1)&policy=eyJ9"
	pngBytes := makePNG(t, color.RGBA{R: 10, G: 20, B: 30, A: 255})
	b64PNG := base64.StdEncoding.EncodeToString(pngBytes)

	cases := []struct {
		name       string
		body       string
		wantURL    string
		wantBase64 bool
	}{
		{"Markdown带签名括号query", `{"choices":[{"message":{"role":"assistant","content":"![Generated Image](` + signed + `)"}}]}`, signed, false},
		{"Markdown可选title", `{"choices":[{"message":{"content":"![x](https://cdn.example.test/ok.png \"标题\")"}}]}`, "https://cdn.example.test/ok.png", false},
		{"Markdown转义括号", `{"choices":[{"message":{"content":"![x](https://cdn.example.test/p\\(1\\).png)"}}]}`, "https://cdn.example.test/p(1).png", false},
		{"裸dataURI", `{"choices":[{"message":{"content":"` + imageDataURIFromBytes(pngBytes, "image/png") + `"}}]}`, "", true},
		{"Markdown内嵌Base64", `{"choices":[{"message":{"content":"![Generated Image](data:image/png;base64,` + b64PNG + `)"}}]}`, "", true},
		{"结构化content块", `{"choices":[{"message":{"content":[{"type":"text","text":"ok"},{"type":"image_url","image_url":{"url":"https://cdn.example.test/struct"}}]}}]}`, "https://cdn.example.test/struct", false},
		{"显式urls数组多图", `{"urls":["https://cdn.example.test/1","https://cdn.example.test/2"],"choices":[{"message":{"content":"![a](https://cdn.example.test/1)\n\n![b](https://cdn.example.test/2)"}}]}`, "", false},
		{"多choices", `{"choices":[{"message":{"content":"![a](https://cdn.example.test/1)"}},{"message":{"content":"![b](https://cdn.example.test/2)"}}]}`, "", false},
		{"独立URL", `{"choices":[{"message":{"content":"  https://cdn.example.test/standalone.png?sig=abc%3D  \n"}}]}`, "https://cdn.example.test/standalone.png?sig=abc%3D", false},
		{"message.images", `{"choices":[{"message":{"images":[{"image_url":{"url":"https://cdn.example.test/msg-arr.png"}}],"content":"done"}}]}`, "https://cdn.example.test/msg-arr.png", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			items, aerr := ParseImageResponse([]byte(tc.body), ParserAuto)
			if aerr != nil {
				t.Fatalf("解析失败: %v", aerr)
			}
			if tc.wantBase64 {
				if len(items) != 1 || items[0].Base64 == "" || items[0].MIME != "image/png" || !strings.HasPrefix(items[0].Base64, b64PNG[:12]) {
					t.Fatalf("Base64 条目异常: %+v", items)
				}
			} else if tc.wantURL != "" {
				if len(items) != 1 || items[0].URL != tc.wantURL {
					t.Fatalf("URL 未逐字保留: got=%q want=%q", items[0].URL, tc.wantURL)
				}
			}
			if tc.name == "显式urls数组多图" && (len(items) != 2 || items[0].URL != "https://cdn.example.test/1" || items[1].URL != "https://cdn.example.test/2") {
				t.Fatalf("urls 数组不应与 content 重复累加: %+v", items)
			}
			if tc.name == "多choices" && len(items) != 2 {
				t.Fatalf("多 choices 应得到 2 张: %+v", items)
			}
		})
	}

	negative := []string{
		`{"choices":[{"message":{"content":"详情见 https://example.com/help 和 [文档](https://example.com/doc.png)"}}]}`,
		`{"choices":[{"message":{"content":"https://example.com/help"}}]}`,
		`{"choices":[{"message":{"reasoning_content":"![x](https://cdn.example.test/reason.png)","content":"稍等"}}]}`,
		`{"choices":[{"message":{"content":"生成失败，错误页面 https://help.example.com/err"}}]}`,
		`{"error":{"message":"quota exhausted at https://x.test/a.png?sig=SECRET"},"choices":[]}`,
		`{"choices":[]}`,
		`not-json`,
	}
	for _, body := range negative {
		if items, aerr := ParseImageResponse([]byte(body), ParserAuto); aerr == nil || len(items) > 0 {
			t.Fatalf("负例不应解析出图片: body=%s items=%+v err=%v", body, items, aerr)
		}
	}

	// url 渲染：URL 原样输出；只有 Base64 时明确提示改用 b64_json，绝不伪装 data URI。
	itemsURL := []MediaItem{{URL: signed}}
	out, _, aerr := RenderImageResponse(context.Background(), itemsURL, "url", "", nil, FetchPolicy{}, 1700000000)
	if aerr != nil || !strings.Contains(string(out), signed) {
		t.Fatalf("url 输出失败: %s %v", out, aerr)
	}
	baseOnly := []MediaItem{{Base64: b64PNG, MIME: "image/png"}}
	if _, _, aerr := RenderImageResponse(context.Background(), baseOnly, "url", "", nil, FetchPolicy{}, 1700000000); aerr == nil || !strings.Contains(aerr.Message, "b64_json") {
		t.Fatalf("Base64-only 请求 url 应明确提示改用 b64_json: %v", aerr)
	}

	// b64_json 渲染：远程 URL 走受控下载，纯 Base64 不带前缀；上游已是 Base64 时不重复下载。
	ff := &fakeFetcher{defaultData: pngBytes}
	outB64, _, aerr := RenderImageResponse(context.Background(), itemsURL, "b64_json", "", ff, FetchPolicy{}, 1700000000)
	if aerr != nil {
		t.Fatal(aerr)
	}
	var parsed struct {
		Created int64               `json:"created"`
		Data    []map[string]string `json:"data"`
	}
	if err := json.Unmarshal(outB64, &parsed); err != nil {
		t.Fatal(err)
	}
	gotB64 := parsed.Data[0]["b64_json"]
	if strings.Contains(gotB64, "data:") || gotB64 != b64PNG || parsed.Created != 1700000000 || len(ff.calls) != 1 {
		t.Fatalf("b64_json 结果不符: %s", outB64)
	}
	ffClean := &fakeFetcher{defaultData: pngBytes}
	if _, _, aerr := RenderImageResponse(context.Background(), baseOnly, "b64_json", "", ffClean, FetchPolicy{}, 1700000000); aerr != nil || len(ffClean.calls) != 0 {
		t.Fatalf("上游已给 Base64 不应重复下载: calls=%d err=%v", len(ffClean.calls), aerr)
	}
}

func TestVideoRequestMappingAndValidation(t *testing.T) {
	flowEff, _ := Resolve(&Config{Profile: strPtr("flow")}, nil)
	prep, aerr := PrepareVideoRequest(BuildOptions{
		Ctx: context.Background(), Config: flowEff, UpstreamModel: "omni-1.2-flash", InboundPath: "videos",
		Payload: mustCanonical(t, `{"model":"flow-omni-1.2-flash","prompt":"一只黑色小猫坐在窗台上","seconds":4,"size":"1280x720"}`),
	})
	if aerr != nil {
		t.Fatal(aerr)
	}
	cb, _ := prep.ChatBody("omni-1.2-flash")
	var chat map[string]any
	_ = json.Unmarshal(cb, &chat)
	gc := chat["generationConfig"].(map[string]any)
	if gc["videoConfig"].(map[string]any)["durationSeconds"] != float64(4) || gc["imageConfig"].(map[string]any)["aspectRatio"] != "16:9" {
		t.Fatalf("Flow 视频参数映射不符源码: %s", cb)
	}
	if _, hasSize := gc["imageConfig"].(map[string]any)["imageSize"]; hasSize {
		t.Fatal("默认 720p 不应写 360p 档位")
	}

	res360, aerr := PrepareVideoRequest(BuildOptions{
		Ctx: context.Background(), Config: flowEff, UpstreamModel: "omni-1.2-flash", InboundPath: "videos/generations",
		Payload: mustCanonical(t, `{"prompt":"x","duration":"6","resolution":"360p","aspect_ratio":"9:16"}`),
	})
	if aerr != nil || res360.Seconds != "6" {
		t.Fatalf("duration/360p/9:16 映射失败: %+v %v", res360, aerr)
	}
	cb360, _ := res360.ChatBody("omni-1.2-flash")
	if !strings.Contains(string(cb360), `"imageSize":"360p"`) || !strings.Contains(string(cb360), `"aspectRatio":"9:16"`) || !strings.Contains(string(cb360), `"durationSeconds":6`) {
		t.Fatalf("360p/duration 未写入 chat body: %s", cb360)
	}

	badBodies := []string{
		`{"prompt":"x","seconds":2}`, // Omni 不支持会被上游静默改成 8s
		`{"prompt":"x","seconds":16}`,
		`{"prompt":"x","resolution":"1080p"}`, // 避免高清放大积分
		`{"prompt":"x","negative_prompt":"blur"}`,
		`{"prompt":"x","enable_audio":false}`,
		`{"prompt":"x","seconds":4,"duration":8}`,
		`{"prompt":"x","aspect_ratio":"1:1"}`,
	}
	for _, b := range badBodies {
		if _, aerr := PrepareVideoRequest(BuildOptions{
			Ctx: context.Background(), Config: flowEff, UpstreamModel: "omni-1.2-flash", InboundPath: "videos",
			Payload: mustCanonical(t, b),
		}); aerr == nil || aerr.Status != 400 {
			t.Fatalf("非法视频参数应 400: %s -> %v", b, aerr)
		}
	}

	// 参考图最多 3 张；第 4 张拒绝。
	uri := imageDataURIFromBytes(makePNG(t, color.RGBA{R: 1, A: 255}), "image/png")
	tooMany := fmt.Sprintf(`{"prompt":"x","reference_images":[%q,%q,%q,%q]}`, uri, uri, uri, uri)
	if _, aerr := PrepareVideoRequest(BuildOptions{
		Ctx: context.Background(), Config: flowEff, UpstreamModel: "omni-1.2-flash", InboundPath: "videos",
		Payload: mustCanonical(t, tooMany),
	}); aerr == nil || aerr.Code != "too_many_images" {
		t.Fatalf("4 张参考图应拒绝: %v", aerr)
	}

	// input_reference + image 多图多模态顺序。
	p2, aerr := PrepareVideoRequest(BuildOptions{
		Ctx: context.Background(), Config: flowEff, UpstreamModel: "omni-1.2-flash", InboundPath: "videos",
		Payload: mustCanonical(t, fmt.Sprintf(`{"prompt":"让猫走动","input_reference":%q,"image":%q}`, uri, uri)),
	})
	if aerr != nil || len(p2.Images) != 2 {
		t.Fatalf("参考图字段解析失败: %+v %v", p2, aerr)
	}
}

func TestVideoResponseParsing(t *testing.T) {
	cases := []string{
		"{\"choices\":[{\"message\":{\"content\":\"<video src=\\\"https://cdn.example.test/a.mp4?sig=1&b=2\\\" controls></video>\"}}]}",
		"{\"choices\":[{\"message\":{\"content\":\"<video src='https://cdn.example.test/a.mp4?sig=1&b=2' data-media-id='m1' controls style='max-width:100%'>\\n</video>\"}}]}",
		"{\"choices\":[{\"message\":{\"content\":\"```html\\n<video src='https://cdn.example.test/a.mp4?sig=1&b=2' controls></video>\\n```\"}}]}",
		"{\"choices\":[{\"message\":{\"content\":\"<video controls><source src=\\\"https://cdn.example.test/a.mp4?sig=1&b=2\\\" type=\\\"video/mp4\\\"></video>\"}}]}",
		"{\"video_url\":\"https://cdn.example.test/a.mp4?sig=1&b=2\"}",
		"{\"videos\":[\"https://cdn.example.test/a.mp4?sig=1&b=2\"]}",
	}
	for i, body := range cases {
		items, aerr := ParseVideoResponse([]byte(body), ParserFlow, "https://upstream.example.test")
		if aerr != nil || len(items) != 1 || items[0].URL != "https://cdn.example.test/a.mp4?sig=1&b=2" {
			t.Fatalf("case %d 解析失败: items=%+v err=%v", i, items, aerr)
		}
	}

	// HTML 实体 &amp; 还原一次；恶意 script/onload 被丢弃；相对路径按 baseURL 解析。
	mal := `<script>alert(1)</script><video onload="evil()" src='https://cdn.example.test/v.mp4?a=1&amp;b=2' controls></video>`
	items, aerr := ParseVideoResponse([]byte(`{"choices":[{"message":{"content":`+strconv.Quote(mal)+`}}]}`), ParserAuto, "https://upstream.example.test")
	if aerr != nil || len(items) != 1 || items[0].URL != "https://cdn.example.test/v.mp4?a=1&b=2" {
		t.Fatalf("实体/恶意属性处理错误: %+v %v", items, aerr)
	}

	neg := []string{
		`{"choices":[{"message":{"content":"<video src='javascript:alert(1)'></video>"}}]}`,
		`{"choices":[{"message":{"content":"去看 https://example.com/help 获取帮助"}}]}`,
		`{"choices":[{"message":{"content":"<video src='https://cdn.example.test/a.mp4'"}}]}`, // 未闭合标签
		`{"error":{"message":"failed https://x/a.mp4?token=secret"}}`,
	}
	for _, b := range neg {
		if _, aerr := ParseVideoResponse([]byte(b), ParserAuto, "https://upstream.example.test"); aerr == nil {
			t.Fatalf("视频负例应拒绝: %s", b)
		}
	}

	// 合法视频 data URI
	mp4 := []byte{0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm', 0, 0, 0, 0, 'i', 's', 'o', 'm'}
	du := "data:video/mp4;base64," + base64.StdEncoding.EncodeToString(mp4)
	vitems, vaerr := ParseVideoResponse([]byte(`{"choices":[{"message":{"content":"`+du+`"}}]}`), ParserAuto, "")
	if vaerr != nil || len(vitems) != 1 || vitems[0].MIME != "video/mp4" {
		t.Fatalf("视频 data URI 解析失败: %v", vaerr)
	}
}

type fakeResolver struct{ byHost map[string][]string }

func (r *fakeResolver) LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error) {
	ips, ok := r.byHost[host]
	if !ok {
		return nil, fmt.Errorf("nxdomain")
	}
	out := make([]net.IPAddr, 0, len(ips))
	for _, s := range ips {
		out = append(out, net.IPAddr{IP: net.ParseIP(s)})
	}
	return out, nil
}

func TestSafeFetcherSecurityAndLimits(t *testing.T) {
	pngBytes := makePNG(t, color.RGBA{R: 5, G: 6, B: 7, A: 255})
	var mu sync.Mutex
	var headersSeen []http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		headersSeen = append(headersSeen, r.Header.Clone())
		mu.Unlock()
		switch r.URL.Path {
		case "/tmp/a.png", "/ok.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngBytes)
		case "/redirect-private":
			http.Redirect(w, r, "http://169.254.169.254/latest/meta-data", http.StatusFound)
		case "/redirect-local-other":
			http.Redirect(w, r, "http://localhost:1/admin", http.StatusFound)
		case "/redirect-admin":
			http.Redirect(w, r, "/admin", http.StatusFound)
		case "/tmp/redir.png":
			http.Redirect(w, r, "/admin", http.StatusFound)
		case "/big.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(bytes.Repeat(pngBytes, 200)) // 超过本用例 1 KiB 上限
		case "/fake.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = io.WriteString(w, "<html><body>not an image</body></html>")
		case "/slow.png":
			time.Sleep(400 * time.Millisecond)
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngBytes)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	u, _ := url.Parse(srv.URL)
	port := u.Port()

	resolver := &fakeResolver{byHost: map[string][]string{
		"public-cdn.example":   {"93.184.216.34"},
		"private-dns.example":  {"10.1.2.3"},
		"mixed-rebind.example": {"127.0.0.1", "93.184.216.34"},
		"localhost":            {"127.0.0.1"},
	}}
	f := NewSafeFetcherWithLimits(1, resolver)
	var muDial sync.Mutex
	var dialedHosts []string
	var dialCount atomic.Int32
	f.dialOverride = func(ctx context.Context, network, address string) (net.Conn, error) {
		host, _, _ := net.SplitHostPort(address)
		muDial.Lock()
		dialedHosts = append(dialedHosts, host)
		muDial.Unlock()
		dialCount.Add(1)
		// 把已验证的公网 IP 字面量映射到本地测试服务器端口（验证 DialContext 传入的是已验证 IP 而非域名）。
		d := &net.Dialer{Timeout: 2 * time.Second}
		return d.DialContext(ctx, network, net.JoinHostPort("127.0.0.1", port))
	}

	basePolicy := FetchPolicy{MaxBytes: 32 << 10, Timeout: 2 * time.Second, MaxRedirects: 3, RejectStatus: 400}

	// 1) 未授权内网、loopback、metadata、CGNAT、IPv4-mapped IPv6 全部拒绝。
	for _, badURL := range []string{
		"http://127.0.0.1:" + port + "/ok.png",
		"http://10.0.0.1/x.png",
		"http://169.254.169.254/latest/meta-data",
		"http://100.100.100.200/latest/meta-data",
		"http://[::ffff:127.0.0.1]/x.png",
		"http://[fd00::1]/x.png",
		"http://private-dns.example/x.png",
		"file:///etc/passwd",
	} {
		if _, aerr := f.Fetch(context.Background(), badURL, basePolicy, FetchImage); aerr == nil || aerr.Code != "ssrf_blocked" {
			t.Fatalf("SSRF 地址未被拦截: %s -> %v", badURL, aerr)
		}
	}

	// 2) 公网域名正常下载，且 dialContext 传入的是已验证 IP 而非原始域名；不带任何凭据头。
	media, aerr := f.Fetch(context.Background(), "http://public-cdn.example/ok.png", basePolicy, FetchImage)
	if aerr != nil || !bytes.Equal(media.Bytes, pngBytes) {
		t.Fatalf("公网媒体下载失败: %v", aerr)
	}
	muDial.Lock()
	if len(dialedHosts) != 1 || dialedHosts[0] != "93.184.216.34" {
		t.Fatalf("DialContext 应直连已验证 IP，实得 %v", dialedHosts)
	}
	muDial.Unlock()
	mu.Lock()
	lastHdr := headersSeen[len(headersSeen)-1]
	mu.Unlock()
	for _, h := range []string{"Authorization", "Cookie", "X-Api-Key"} {
		if lastHdr.Get(h) != "" {
			t.Fatalf("媒体下载不应携带凭据头 %s", h)
		}
	}

	// 3) DNS 重绑定混合解析：只拨公网 IP，不拨 127.0.0.1。
	dialedHosts = nil
	if _, aerr := f.Fetch(context.Background(), "http://mixed-rebind.example/ok.png", basePolicy, FetchImage); aerr != nil {
		t.Fatalf("混合解析中的公网 IP 应可用: %v", aerr)
	}
	muDial.Lock()
	for _, h := range dialedHosts {
		if h != "93.184.216.34" {
			t.Fatalf("混有私网解析时不允许拨私网: %v", dialedHosts)
		}
	}
	muDial.Unlock()

	// 4) 重定向后目标检查（公网 URL 重定向到 metadata / loopback 被拒绝且不拨号）。
	beforeDial := dialCount.Load()
	for _, path := range []string{"/redirect-private", "/redirect-local-other"} {
		if _, aerr := f.Fetch(context.Background(), "http://public-cdn.example"+path, basePolicy, FetchImage); aerr == nil {
			t.Fatalf("重定向到内网目标应被拒绝: %s", path)
		}
	}
	if dialCount.Load() > beforeDial+2 {
		// 最多只拨了第一跳公网连接，绝不拨第二跳 metadata/localhost。
		t.Fatalf("重定向到私网后发生了额外拨号: before=%d after=%d", beforeDial, dialCount.Load())
	}

	// 5) 显式 origin 私网授权精确绑定 host:port 与路径前缀。
	origin := "http://127.0.0.1:" + port
	explicitPolicy := basePolicy
	explicitPolicy.AllowedOrigins = []string{origin}
	if _, aerr := f.Fetch(context.Background(), origin+"/admin", explicitPolicy, FetchImage); aerr != nil {
		// /admin 返回 404 -> 属于 HTTP 404 下载失败（说明私网连接已允许），而不是 ssrf_blocked。
		if aerr.Code == "ssrf_blocked" {
			t.Fatal("显式 AllowedOrigins 应允许该 origin")
		}
	}
	if _, aerr := f.Fetch(context.Background(), origin+"/ok.png", explicitPolicy, FetchImage); aerr != nil {
		t.Fatalf("显式 origin 下载失败: %v", aerr)
	}
	// 同 origin 不同 host 写法（localhost vs 127.0.0.1）不共享显式私网许可。
	if _, aerr := f.Fetch(context.Background(), "http://localhost:"+port+"/ok.png", explicitPolicy, FetchImage); aerr == nil || aerr.Code != "ssrf_blocked" {
		t.Fatalf("AllowedOrigins 必须精确匹配 origin host: %v", aerr)
	}
	// 供应商自身 /tmp/ 缓存规则：允许 /tmp/，拒绝同源 /admin 及重定向跳出 /tmp/。
	cachePolicy := basePolicy
	cachePolicy.SameOrigin = origin
	cachePolicy.SameOriginPathPrefix = "/tmp/"
	if _, aerr := f.Fetch(context.Background(), origin+"/tmp/a.png", cachePolicy, FetchImage); aerr != nil {
		t.Fatalf("同源 /tmp/ 缓存应允许: %v", aerr)
	}
	if _, aerr := f.Fetch(context.Background(), origin+"/admin", cachePolicy, FetchImage); aerr == nil || aerr.Code != "ssrf_blocked" {
		t.Fatalf("同源非 /tmp/ 路径不应获得私网豁免: %v", aerr)
	}
	if _, aerr := f.Fetch(context.Background(), origin+"/tmp/a.png", cachePolicy, FetchImage); aerr != nil {
		t.Fatal(aerr)
	}
	// 同源 /tmp/ 下的首跳 URL 重定向到非 /tmp/ 路径时，私网豁免也必须立即失效。
	if _, aerr := f.Fetch(context.Background(), origin+"/tmp/redir.png", cachePolicy, FetchImage); aerr == nil || aerr.Code != "ssrf_blocked" {
		t.Fatalf("从 /tmp/ 重定向跳出到非豁免路径应拒绝: %v", aerr)
	}

	// 6) 超大文件（Content-Length 与实际流）和伪造 MIME 拒绝。
	smallPolicy := explicitPolicy
	smallPolicy.MaxBytes = 1024
	if _, aerr := f.Fetch(context.Background(), origin+"/big.png", smallPolicy, FetchImage); aerr == nil || aerr.Code != "media_too_large" {
		t.Fatalf("超大图片应终止: %v", aerr)
	}
	if _, aerr := f.Fetch(context.Background(), origin+"/fake.png", explicitPolicy, FetchImage); aerr == nil || aerr.Code != "unsupported_media_type" {
		t.Fatalf("伪造 MIME 的 HTML 应拒绝: %v", aerr)
	}

	// 7) 下载超时及时返回。
	timeoutPolicy := explicitPolicy
	timeoutPolicy.Timeout = 60 * time.Millisecond
	start := time.Now()
	_, terr := f.Fetch(context.Background(), origin+"/slow.png", timeoutPolicy, FetchImage)
	if terr == nil || time.Since(start) > 300*time.Millisecond {
		t.Fatalf("慢下载应在超时内终止: elapsed=%v err=%v", time.Since(start), terr)
	}
}

func mustCanonical(t *testing.T, raw string) *canonical.Value {
	t.Helper()
	v, err := canonical.ParseString(raw)
	if err != nil {
		t.Fatalf("测试 JSON 解析失败: %v", err)
	}
	return v
}

func canonicalNull() *canonical.Value { return canonical.NewNull() }

func mustCanonicalOrNil(raw string) *canonical.Value {
	v, _ := canonical.ParseString(raw)
	return v
}

func buildTestMultipart(t *testing.T, fields []struct {
	name, filename, ctype string
	data                  []byte
}) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	for _, f := range fields {
		hdr := textproto.MIMEHeader{}
		disp := fmt.Sprintf(`form-data; name="%s"`, f.name)
		if f.filename != "" {
			disp += fmt.Sprintf(`; filename="%s"`, f.filename)
		}
		hdr.Set("Content-Disposition", disp)
		if f.ctype != "" {
			hdr.Set("Content-Type", f.ctype)
		}
		part, err := w.CreatePart(hdr)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = part.Write(f.data)
	}
	_ = w.Close()
	return buf.Bytes(), w.FormDataContentType()
}
