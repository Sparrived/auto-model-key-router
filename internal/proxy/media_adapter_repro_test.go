package proxy

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sparrived/auto-model-key-router/internal/canonical"
	"github.com/Sparrived/auto-model-key-router/internal/config"
	"github.com/Sparrived/auto-model-key-router/internal/upstream"
)

type capturedUpstreamRequest struct {
	method        string
	path          string
	rawQuery      string
	authorization string
	cookie        string
	traceID       string
	contentType   string
	body          []byte
}

type multipartPart struct {
	field       string
	filename    string
	contentType string
	data        string
}

func buildMultipartParts(t *testing.T, parts []multipartPart) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	for _, part := range parts {
		header := make(map[string][]string)
		disp := fmt.Sprintf(`form-data; name=%q`, part.field)
		if part.filename != "" {
			disp += fmt.Sprintf(`; filename=%q`, part.filename)
		}
		header["Content-Disposition"] = []string{disp}
		if part.contentType != "" {
			header["Content-Type"] = []string{part.contentType}
		}
		w, err := writer.CreatePart(header)
		if err != nil {
			t.Fatalf("CreatePart 失败: %v", err)
		}
		if _, err := io.WriteString(w, part.data); err != nil {
			t.Fatalf("写 multipart part 失败: %v", err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("关闭 multipart writer 失败: %v", err)
	}
	return buf.Bytes(), writer.FormDataContentType()
}

func tinyPNG(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 3, 2))); err != nil {
		t.Fatalf("编码 PNG 失败: %v", err)
	}
	return buf.Bytes()
}

func tinyJPEG(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 2, 3)), nil); err != nil {
		t.Fatalf("编码 JPEG 失败: %v", err)
	}
	return buf.Bytes()
}

func mustParseCanonical(t *testing.T, raw string) *canonical.Value {
	t.Helper()
	v, err := canonical.ParseString(raw)
	if err != nil {
		t.Fatalf("解析测试 JSON 失败: %v", err)
	}
	return v
}

func dataURIPNG(t *testing.T) string {
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(tinyPNG(t))
}

// chatOnlyUpstream 模拟只实现 /v1/chat/completions 的媒体供应商（如 Flow2API）：
// 任何 /v1/images/* 与 /v1/videos* 原生媒体路径一律返回 404。
func chatOnlyUpstream(t *testing.T, chatResponder func(model string, payload map[string]any) string) (*httptest.Server, *[]capturedUpstreamRequest, *sync.Mutex) {
	t.Helper()
	var mu sync.Mutex
	calls := &[]capturedUpstreamRequest{}

	pngBytes := tinyPNG(t)
	mp4Bytes := []byte{0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm', 0, 0, 0, 0, 'i', 's', 'o', 'm'}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		*calls = append(*calls, capturedUpstreamRequest{
			method: r.Method, path: r.URL.Path, rawQuery: r.URL.RawQuery,
			authorization: r.Header.Get("Authorization"), cookie: r.Header.Get("Cookie"), traceID: r.Header.Get(traceHeader),
			contentType: r.Header.Get("Content-Type"), body: body,
		})
		mu.Unlock()

		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/chat/completions":
			var payload map[string]any
			if err := json.Unmarshal(body, &payload); err != nil {
				http.Error(w, `{"error":{"message":"bad json"}}`, http.StatusBadRequest)
				return
			}
			if r.Header.Get("Authorization") != "Bearer upstream-secret-key" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":{"message":"invalid upstream api key"}}`))
				return
			}
			model, _ := payload["model"].(string)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, chatResponder(model, payload))
		case r.Method == http.MethodGet && r.URL.Path == "/tmp/cat.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngBytes)
		case r.Method == http.MethodGet && r.URL.Path == "/tmp/clip.mp4":
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = w.Write(mp4Bytes)
		default:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"detail":"Not Found"}`))
		}
	}))
	t.Cleanup(srv.Close)
	return srv, calls, &mu
}

func mediaReproConfig(t *testing.T, baseURL string, adapterJSON string, targetAdapterJSON string) *config.RouterConfig {
	t.Helper()
	targetExtra := ""
	if targetAdapterJSON != "" {
		targetExtra = `,"media_adapter":` + targetAdapterJSON
	}
	providerExtra := ""
	if adapterJSON != "" {
		providerExtra = `,"media_adapter":` + adapterJSON
	}
	raw := fmt.Sprintf(`{
		"config_version": 4,
		"local_api_key": "local-test-key",
		"request_timeout": 30,
		"providers": {
			"vendor-a": {
				"base_url": %q,
				"keys": {"main": {"api_key": "upstream-secret-key", "enabled": true}}%s
			}
		},
		"models": {
			"flow-banana-3": {
				"routing_mode": "round_robin",
				"targets": [{"provider": "vendor-a", "key": "main", "upstream_model": "nano-banana-3"%s}]
			},
			"flow-omni-1.2-flash": {
				"routing_mode": "round_robin",
				"targets": [{"provider": "vendor-a", "key": "main", "upstream_model": "omni-1.2-flash"%s}]
			}
		}
	}`, baseURL, providerExtra, targetExtra, targetExtra)
	cfg, err := config.FromDict(mustParseCanonical(t, raw))
	if err != nil {
		t.Fatalf("FromDict 失败: %v", err)
	}
	cfg.MetricsDBPath = filepath.Join(t.TempDir(), "metrics.db")
	return cfg
}

func useRealUpstreamClient(t *testing.T, env *testEnv) {
	t.Helper()
	client := upstream.New(upstream.Config{
		RequestTimeout:   30 * time.Second,
		FirstByteTimeout: 30 * time.Second,
	})
	env.resources.HTTPClient = client
	t.Cleanup(client.CloseIdleConnections)
	t.Cleanup(func() {
		if closer, ok := any(env.handler).(interface{ CloseMediaTasks() }); ok {
			closer.CloseMediaTasks()
		}
	})
}

func TestMediaAdapterReproMultipartImageEditChatOnlyUpstream(t *testing.T) {
	imgURL := "https://cdn.example.test/images/out.png?sig=a%2Bb%28c%29&expires=1700003600"
	srv, calls, mu := chatOnlyUpstream(t, func(model string, _ map[string]any) string {
		return fmt.Sprintf(`{"id":"chatcmpl-1","object":"chat.completion","created":1700000000,"model":%q,"choices":[{"index":0,"message":{"role":"assistant","content":"![Generated Image](%s)"},"finish_reason":"stop"}]}`, model, imgURL)
	})
	cfg := mediaReproConfig(t, srv.URL, `{"image_generation":"chat_completions","image_edit":"chat_completions","video_generation":"chat_completions","profile":"flow","response_parser":"auto"}`, "")
	env := newTestEnv(t, cfg, Options{})
	useRealUpstreamClient(t, env)

	// 故意把图片文件放在 model 字段之前，并混合 image 与 image[] 上传两张参考图。
	body, contentType := buildMultipartParts(t, []multipartPart{
		{field: "image", filename: "first.png", contentType: "image/png", data: string(tinyPNG(t))},
		{field: "prompt", data: "把橙色圆形改成橘猫头像"},
		{field: "image[]", filename: "second.jpg", contentType: "image/jpeg", data: string(tinyJPEG(t))},
		{field: "model", data: "flow-banana-3"},
		{field: "size", data: "1024x1024"},
		{field: "response_format", data: "url"},
	})

	rec := env.request(http.MethodPost, "images/edits", string(body), map[string]string{"Content-Type": contentType})
	if rec.Code != http.StatusOK {
		t.Fatalf("图片编辑期望 HTTP 200，实得 %d: %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("响应不是标准 Images JSON: %v (%s)", err, rec.Body.String())
	}
	if len(out.Data) != 1 || out.Data[0]["url"] != imgURL {
		t.Fatalf("Images data 不符: %+v", out.Data)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(*calls) != 1 || (*calls)[0].path != "/v1/chat/completions" {
		t.Fatalf("上游应只收到一次 /v1/chat/completions，实得 %+v", *calls)
	}
	up := (*calls)[0]
	if strings.Contains(string(up.body), "flow-banana-3") || !strings.Contains(string(up.body), "nano-banana-3") {
		t.Fatalf("上游 model 应为解析后的 nano-banana-3: %s", up.body)
	}
	if strings.Contains(up.contentType, "multipart") {
		t.Fatalf("转换后 Content-Type 不应仍为 multipart: %s", up.contentType)
	}
}

func TestMediaAdapterReproJSONImageGenerationChatOnlyUpstream(t *testing.T) {
	srv, calls, mu := chatOnlyUpstream(t, func(model string, _ map[string]any) string {
		return fmt.Sprintf(`{"created":1700000000,"choices":[{"message":{"role":"assistant","content":"![Generated Image](https://cdn.example.test/gen.png)"}}],"model":%q}`, model)
	})
	cfg := mediaReproConfig(t, srv.URL, `{"image_generation":"chat_completions","profile":"flow"}`, "")
	env := newTestEnv(t, cfg, Options{})
	useRealUpstreamClient(t, env)

	rec := env.request(http.MethodPost, "images/generations",
		`{"model":"flow-banana-3","prompt":"一只戴着橙色围巾的黑色小猫","n":1,"size":"1024x1024","response_format":"url"}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("图片生成期望 HTTP 200，实得 %d: %s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(*calls) != 1 || (*calls)[0].path != "/v1/chat/completions" {
		t.Fatalf("上游路径不符: %+v", *calls)
	}
}

func TestMediaAdapterReproAsyncVideoLifecycle(t *testing.T) {
	videoURL := ""
	srv, calls, mu := chatOnlyUpstream(t, func(model string, _ map[string]any) string {
		if model == "omni-1.2-flash" {
			return fmt.Sprintf(`{"choices":[{"message":{"role":"assistant","content":"<video src='%s/tmp/clip.mp4?token=secret' controls></video>"}}]}`, strings.TrimSuffix(videoURL, "/"))
		}
		return `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`
	})
	videoURL = srv.URL
	cfg := mediaReproConfig(t, srv.URL, `{"video_generation":"chat_completions","profile":"flow"}`, "")
	env := newTestEnv(t, cfg, Options{})
	useRealUpstreamClient(t, env)

	rec := env.request(http.MethodPost, "videos",
		`{"model":"flow-omni-1.2-flash","prompt":"一只黑色小猫坐在窗台上","seconds":4,"size":"1280x720"}`, nil)
	if rec.Code != http.StatusOK && rec.Code != http.StatusAccepted {
		t.Fatalf("视频提交期望 200/202，实得 %d: %s", rec.Code, rec.Body.String())
	}
	var created struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("解析视频任务响应失败: %v", err)
	}
	if !strings.HasPrefix(created.ID, "video_amkr_") {
		t.Fatalf("本地异步视频任务 ID 应有独立前缀，实得 %q", created.ID)
	}

	deadline := time.Now().Add(8 * time.Second)
	var status string
	for time.Now().Before(deadline) {
		poll := env.request(http.MethodGet, "videos/"+created.ID, "", nil)
		if poll.Code != http.StatusOK {
			t.Fatalf("查询任务失败: %d %s", poll.Code, poll.Body.String())
		}
		var row map[string]any
		_ = json.Unmarshal(poll.Body.Bytes(), &row)
		status, _ = row["status"].(string)
		if status == "completed" || status == "failed" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if status != "completed" {
		t.Fatalf("视频任务最终状态 = %q，期望 completed", status)
	}
	for i := 0; i < 3; i++ {
		poll := env.request(http.MethodGet, "videos/"+created.ID, "", nil)
		if poll.Code != http.StatusOK {
			t.Fatalf("重复轮询失败: %d", poll.Code)
		}
	}
	content := env.request(http.MethodGet, "videos/"+created.ID+"/content", "", nil)
	if content.Code != http.StatusOK || content.Body.Len() == 0 {
		t.Fatalf("下载视频内容失败: %d %s", content.Code, content.Body.String())
	}
	mu.Lock()
	defer mu.Unlock()
	chatCalls := 0
	for _, c := range *calls {
		if c.path == "/v1/chat/completions" {
			chatCalls++
		}
	}
	if chatCalls != 1 {
		t.Fatalf("一个逻辑视频任务只能产生 1 次上游生成，实得 %d", chatCalls)
	}
}
