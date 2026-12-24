package proxy

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sparrived/auto-model-key-router/internal/config"
	"github.com/Sparrived/auto-model-key-router/internal/mediaadapter"
	"github.com/Sparrived/auto-model-key-router/internal/mediatask"
	"github.com/Sparrived/auto-model-key-router/internal/routetrace"
)

type spyHealthPool struct {
	KeyPool
	markFailure atomic.Int32
	markSuccess atomic.Int32
	acquires    atomic.Int32
	releases    atomic.Int32
}

func (s *spyHealthPool) MarkFailure(modelID, keyName string, status *int, retryAfter *float64) {
	s.markFailure.Add(1)
	s.KeyPool.MarkFailure(modelID, keyName, status, retryAfter)
}
func (s *spyHealthPool) MarkSuccess(modelID, keyName string) {
	s.markSuccess.Add(1)
	s.KeyPool.MarkSuccess(modelID, keyName)
}
func (s *spyHealthPool) AcquireKey(modelID, keyName string) error {
	err := s.KeyPool.AcquireKey(modelID, keyName)
	if err == nil {
		s.acquires.Add(1)
	}
	return err
}
func (s *spyHealthPool) NextKey(modelID string, excluded []string, accessKey *config.AccessKeyConfig, affinity string) (config.KeyConfig, error) {
	key, err := s.KeyPool.NextKey(modelID, excluded, accessKey, affinity)
	if err == nil {
		s.acquires.Add(1)
	}
	return key, err
}
func (s *spyHealthPool) ReleaseKey(modelID, keyName string) {
	s.releases.Add(1)
	s.KeyPool.ReleaseKey(modelID, keyName)
}

func installSpyPool(env *testEnv) *spyHealthPool {
	spy := &spyHealthPool{KeyPool: env.pool}
	env.resources.KeyPool = spy
	return spy
}

func TestMediaProxyMixedProvidersTargetOverrideAndNativeChatUnchanged(t *testing.T) {
	// 原生供应商：支持 /images/*、/videos* 与 /chat/completions。
	var nativeCalls []string
	var nativeBodies []string
	var nativeMu sync.Mutex
	nativeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		nativeMu.Lock()
		nativeCalls = append(nativeCalls, r.Method+" "+r.URL.Path)
		nativeBodies = append(nativeBodies, string(b))
		nativeMu.Unlock()
		switch r.URL.Path {
		case "/v1/images/generations", "/v1/images/edits":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"created":11,"data":[{"url":"https://native.example.test/native.png"}]}`)
		case "/v1/chat/completions":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"chat-native","object":"chat.completion","choices":[{"message":{"role":"assistant","content":"![ordinary](https://cdn.example.test/in-chat.png)"}}]}`)
		case "/v1/videos":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"vid_native","object":"video","status":"queued"}`)
		case "/v1/videos/vid_native":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"vid_native","object":"video","status":"completed"}`)
		case "/v1/videos/vid_native/content":
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = w.Write([]byte("native-video-bytes"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer nativeSrv.Close()

	chatSrv, chatCalls, chatMu := chatOnlyUpstream(t, func(model string, payload map[string]any) string {
		return fmt.Sprintf(`{"choices":[{"message":{"role":"assistant","content":"![ok](https://chat.example.test/out.png)"}}],"model":%q}`, model)
	})

	raw := fmt.Sprintf(`{
		"config_version": 4, "local_api_key": "local-test-key", "request_timeout": 15, "max_retries": 3,
		"providers": {
			"native-p": {
				"base_url": %q,
				"media_adapter": {"image_generation": "chat_completions"},
				"keys": {"nk": {"api_key": "native-key-secret", "enabled": true}}
			},
			"chat-p": {
				"base_url": %q,
				"media_adapter": {"image_generation": "chat_completions", "image_edit": "chat_completions", "profile": "flow"},
				"keys": {"ck": {"api_key": "upstream-secret-key", "enabled": true}}
			}
		},
		"models": {
			"mixed-img": {
				"routing_mode": "round_robin",
				"targets": [
					{"provider": "native-p", "key": "nk", "name": "n-slot", "upstream_model": "native-img-up",
					 "media_adapter": {"image_generation": "native", "image_edit": "native"}},
					{"provider": "chat-p", "key": "ck", "name": "c-slot", "upstream_model": "nano-banana-3"}
				]
			},
			"native-video": {
				"targets": [{"provider": "native-p", "key": "nk", "upstream_model": "native-video-up"}]
			}
		},
		"unified_model": {"default": {"primary": {"model": "native-video", "key": null}}, "video": {"primary": {"model": "native-video", "key": null}}}
	}`, nativeSrv.URL, chatSrv.URL)
	cfg, err := config.FromDict(mustParseCanonical(t, raw))
	if err != nil {
		t.Fatal(err)
	}
	cfg.MetricsDBPath = nativeSrv.URL // 覆盖为临时路径避免写相对目录
	cfg.MetricsDBPath = t.TempDir() + "/metrics.db"
	env := newTestEnv(t, cfg, Options{})
	useRealUpstreamClient(t, env)

	// 1) native-slot：target 显式 native 覆盖供应商 image_generation chat 默认，multipart 原样透传并替换 model。
	mb, mct := buildMultipartParts(t, []multipartPart{
		{field: "prompt", data: "原生编辑"},
		{field: "image", filename: "a.png", contentType: "image/png", data: string(tinyPNG(t))},
		{field: "model", data: "mixed-img[n-slot]"},
	})
	r1 := env.request(http.MethodPost, "images/edits", string(mb), map[string]string{"Content-Type": mct})
	if r1.Code != 200 || !strings.Contains(r1.Body.String(), `"https://native.example.test/native.png"`) {
		t.Fatalf("native 槽位编辑失败: %d %s", r1.Code, r1.Body.String())
	}
	r1g := env.request(http.MethodPost, "images/generations", `{"model":"mixed-img[n-slot]","prompt":"原生生成","size":"1024x1024"}`, nil)
	if r1g.Code != 200 || !strings.Contains(r1g.Body.String(), "native.png") {
		t.Fatalf("native 槽位生成失败: %d %s", r1g.Code, r1g.Body.String())
	}

	// 2) chat-slot：继承供应商 chat_completions -> 转到 chat-p 的 /v1/chat/completions。
	r2 := env.request(http.MethodPost, "images/edits", `{"model":"mixed-img[c-slot]","prompt":"chat 编辑"}`, nil)
	if r2.Code != 200 || !strings.Contains(r2.Body.String(), "chat.example.test/out.png") {
		t.Fatalf("chat 槽位编辑失败: %d %s", r2.Code, r2.Body.String())
	}

	// 3) 原生 Chat Completions 不被二次转换：即使目标支持媒体 chat 适配，chat 响应原样返回而非 Images JSON。
	rChat := env.request(http.MethodPost, "chat/completions", `{"model":"mixed-img[n-slot]","messages":[{"role":"user","content":"hi"}]}`, nil)
	if rChat.Code != 200 || !strings.Contains(rChat.Body.String(), `"object":"chat.completion"`) || strings.Contains(rChat.Body.String(), `"data"`) {
		t.Fatalf("原生 Chat 响应被错误转换: %d %s", rChat.Code, rChat.Body.String())
	}

	// 4) 原生视频接口（创建、查询、下载）完全保持原生透传。
	rv := env.request(http.MethodPost, "videos", `{"model":"native-video","prompt":"v"}`, nil)
	if rv.Code != 200 || !strings.Contains(rv.Body.String(), `"vid_native"`) {
		t.Fatalf("原生视频创建被本地任务拦截: %d %s", rv.Code, rv.Body.String())
	}
	rvq := env.request(http.MethodGet, "videos/vid_native", "", nil)
	rvc := env.request(http.MethodGet, "videos/vid_native/content", "", nil)
	if rvq.Code != 200 || !strings.Contains(rvq.Body.String(), `"completed"`) || rvc.Code != 200 || rvc.Body.String() != "native-video-bytes" {
		t.Fatalf("原生视频查询/下载异常: q=%d c=%d", rvq.Code, rvc.Code)
	}

	nativeMu.Lock()
	joinedNative := strings.Join(nativeCalls, ",")
	nativeMu.Unlock()
	if !strings.Contains(joinedNative, "POST /v1/images/edits") || !strings.Contains(joinedNative, "POST /v1/images/generations") ||
		!strings.Contains(joinedNative, "GET /v1/videos/vid_native") || !strings.Contains(joinedNative, "GET /v1/videos/vid_native/content") {
		t.Fatalf("原生上游未收到预期的原生请求: %s", joinedNative)
	}

	chatMu.Lock()
	defer chatMu.Unlock()
	// chat-p 只应收到 1 次 chat（c-slot 的 image edit），n-slot 的原生图/视频请求都不应打到 chat-p。
	if len(*chatCalls) != 1 || (*chatCalls)[0].path != "/v1/chat/completions" {
		t.Fatalf("chat-p 收到非预期请求: %+v", *chatCalls)
	}
	// 原生上游收到的 multipart 表单中 model 已替换为上游模型名，其余字段保留。
	nativeMu.Lock()
	nb := nativeBodies[0]
	nativeMu.Unlock()
	if !strings.Contains(nb, "原生编辑") || !strings.Contains(nb, "native-img-up") {
		t.Fatalf("原生 multipart 内容异常: %s", nb)
	}
}

func TestMediaProxyImageFailuresNoRetryNoFallbackAndKeyNeutral(t *testing.T) {
	fallbackCalls := 0
	fbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fallbackCalls++
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"created":1,"data":[{"url":"https://should-not-be-used.example/x.png"}]}`)
	}))
	defer fbSrv.Close()

	var chatBodyToReturn atomic.Value
	chatSrv, calls, mu := chatOnlyUpstream(t, func(model string, payload map[string]any) string {
		if v, ok := chatBodyToReturn.Load().(string); ok && v != "" {
			return v
		}
		return `{"choices":[{"message":{"role":"assistant","content":"普通文本，没有图 https://example.com/help"}}]}`
	})

	raw := fmt.Sprintf(`{
		"config_version": 4, "local_api_key": "local-test-key", "request_timeout": 10, "max_retries": 5,
		"providers": {
			"chat-p": {
				"base_url": %q,
				"keys": {"k1": {"api_key": "upstream-secret-key", "enabled": true}, "k2": {"api_key": "sk-two", "enabled": true}}
			},
			"fb-p": {
				"base_url": %q,
				"keys": {"fk": {"api_key": "fb-key", "enabled": true}}
			}
		},
		"models": {
			"img": {
				"routing_mode": "round_robin",
				"targets": [{"provider":"chat-p","key":"k1","upstream_model":"nano-banana-3"}],
				"endpoints": {"image": {"primary": {"model": "img"}, "fallback": {"model": "fb-model"}}}
			},
			"fb-model": {"targets": [{"provider":"fb-p","key":"fk","upstream_model":"fb-up"}]}
		}
	}`, chatSrv.URL, fbSrv.URL)
	cfg, err := config.FromDict(mustParseCanonical(t, raw))
	if err != nil {
		t.Fatal(err)
	}
	// 通过 target 覆盖配置 chat 适配（同时验证目标级覆盖能力）。
	cfg.Models[0].Keys[0].MediaAdapter = mustMediaCfg(t, `{"image_generation":"chat_completions","image_edit":"chat_completions","profile":"flow"}`)
	env := newTestEnv(t, cfg, Options{})
	useRealUpstreamClient(t, env)
	spy := installSpyPool(env)

	// A) HTTP 200 纯文本帮助链接 -> 502 解析失败，无重试、无 fallback、key 健康中性、统计恰好 1 行。
	rA := env.request(http.MethodPost, "images/edits", `{"model":"img","prompt":"画猫","response_format":"url"}`, nil)
	if rA.Code != http.StatusBadGateway || !strings.Contains(rA.Body.String(), "media_result_not_found") {
		t.Fatalf("纯文本响应应返回明确解析错误，实得 %d %s", rA.Code, rA.Body.String())
	}
	mu.Lock()
	chatN := len(*calls)
	mu.Unlock()
	if chatN != 1 || fallbackCalls != 0 {
		t.Fatalf("解析失败不得重试或触发备选模型: chat=%d fallback=%d", chatN, fallbackCalls)
	}
	if spy.markFailure.Load() != 0 || spy.markSuccess.Load() != 0 {
		t.Fatalf("本地解析失败不应冷却或重置 key 健康: fail=%d ok=%d", spy.markFailure.Load(), spy.markSuccess.Load())
	}
	recs := env.metrics.take()
	if len(recs) != 1 {
		t.Fatalf("一个逻辑媒体请求只能记一行指标，实得 %d", len(recs))
	}
	mr := recs[0]
	if mr.StatusCode == nil || *mr.StatusCode != 502 || mr.MediaAdapter != "chat_completions" || mr.UpstreamPath != "/v1/chat/completions" ||
		mr.ErrorStage != "media_parse" || mr.UpstreamStatus == nil || *mr.UpstreamStatus != 200 || mr.APIFormat != "images/edits" ||
		mr.UpstreamModelID == nil || *mr.UpstreamModelID != "nano-banana-3" || mr.CredentialName == "" {
		t.Fatalf("request_media/指标维度不完整: %+v", mr)
	}

	// B) b64_json 下载内网 metadata URL 被安全策略拒绝 -> media_download_failed，key 不冷却，不重试。
	chatBodyToReturn.Store(`{"choices":[{"message":{"content":"![x](http://169.254.169.254/secret.png?sig=SuperSecretSig)"}}]}`)
	rB := env.request(http.MethodPost, "images/edits", `{"model":"img","prompt":"x","response_format":"b64_json"}`, nil)
	if rB.Code != http.StatusBadGateway || !strings.Contains(rB.Body.String(), "media_download_failed") {
		t.Fatalf("不安全下载地址应返回 media_download_failed: %d %s", rB.Code, rB.Body.String())
	}
	if strings.Contains(rB.Body.String(), "SuperSecretSig") {
		t.Fatalf("下游错误信息泄露了签名 query: %s", rB.Body.String())
	}
	if spy.markFailure.Load() != 0 || fallbackCalls != 0 {
		t.Fatalf("本地下载失败不应触发密钥冷却或备选重试: fail=%d fallback=%d", spy.markFailure.Load(), fallbackCalls)
	}
	recsB := env.metrics.take()
	if len(recsB) != 1 || recsB[0].ErrorStage != "media_download" {
		t.Fatalf("下载失败统计错误: %+v", recsB)
	}

	// C) response_format=url 但上游只给 Base64 -> 明确提示改用 b64_json，不伪装 URL、不重试。
	chatBodyToReturn.Store(`{"choices":[{"message":{"content":"![x](` + dataURIPNG(t) + `)"}}]}`)
	rC := env.request(http.MethodPost, "images/edits", `{"model":"img","prompt":"x","response_format":"url"}`, nil)
	if rC.Code != http.StatusBadRequest || !strings.Contains(rC.Body.String(), "b64_json") {
		t.Fatalf("Base64-only 请求 url 应明确报错提示 b64_json: %d %s", rC.Code, rC.Body.String())
	}
	if spy.markFailure.Load() != 0 {
		t.Fatal("response_format 不支持不应惩罚 key")
	}
	env.metrics.take() // 清空已统计的指标，隔离下一组断言

	// D) 参数拒绝（mask / n>1）在发上游前返回 400，且 0 次上游调用、0 条模型生成指标。
	mu.Lock()
	*calls = nil
	mu.Unlock()
	env.metrics.take()
	rMask := env.request(http.MethodPost, "images/edits", `{"model":"img","prompt":"x","mask":"data:image/png;base64,AAAA"}`, nil)
	if rMask.Code != http.StatusBadRequest {
		t.Fatalf("mask 应 400: %d %s", rMask.Code, rMask.Body.String())
	}
	rN := env.request(http.MethodPost, "images/generations", `{"model":"img","prompt":"x","n":99}`, nil)
	if rN.Code != http.StatusBadRequest {
		t.Fatalf("超限 n 应 400: %d %s", rN.Code, rN.Body.String())
	}
	mu.Lock()
	leftCalls := len(*calls)
	mu.Unlock()
	if leftCalls != 0 || env.metrics.Count() != 0 || spy.markFailure.Load() != 0 || fallbackCalls != 0 {
		t.Fatalf("参数拒绝不应触达上游或写模型指标: calls=%d metrics=%d", leftCalls, env.metrics.Count())
	}
	chatBodyToReturn.Store("")
}

func TestMediaProxyB64DownloadUpstreamGenerationAndLogRedaction(t *testing.T) {
	signedURL := ""
	srv2, calls2, mu2 := chatOnlyUpstream(t, func(model string, _ map[string]any) string {
		return fmt.Sprintf(`{"created":1700000001,"choices":[{"message":{"role":"assistant","content":"![img](%s)"}}]}`, signedURL)
	})
	signedURL = srv2.URL + "/tmp/cat.png?X-Amz-Signature=VerySecretSignatureValue&Expires=999"

	cfg := mediaReproConfig(t, srv2.URL, `{"image_generation":"chat_completions","profile":"flow"}`, "")
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	env := newTestEnv(t, cfg, Options{Logger: logger})
	useRealUpstreamClient(t, env)

	rec := env.request(http.MethodPost, "images/generations",
		`{"model":"flow-banana-3","prompt":"猫","response_format":"b64_json"}`,
		map[string]string{"Cookie": "downstream_session=SuperPrivateCookie123", "X-Custom-Auth": "secret-custom"})
	if rec.Code != http.StatusOK {
		t.Fatalf("b64_json 请求失败: %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Data []struct {
			B64 string `json:"b64_json"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Data) != 1 || strings.Contains(out.Data[0].B64, "data:") {
		t.Fatalf("b64_json 格式错误: %s", rec.Body.String())
	}
	gotBytes, err := base64.StdEncoding.DecodeString(out.Data[0].B64)
	if err != nil || !bytes.Equal(gotBytes, tinyPNG(t)) {
		t.Fatal("下载并编码的 b64_json 与源图片字节不一致")
	}

	mu2.Lock()
	defer mu2.Unlock()
	if len(*calls2) != 2 { // 1 次 chat + 1 次 /tmp/cat.png 下载
		t.Fatalf("预期 1 次 chat + 1 次图片下载，实得 %+v", *calls2)
	}
	for _, c := range *calls2 {
		if c.authorization != "" && c.authorization != "Bearer upstream-secret-key" {
			t.Fatalf("上游收到了错误的 Authorization: %s", c.authorization)
		}
		if c.cookie != "" {
			t.Fatalf("上游收到了下游 Cookie: %s", c.cookie)
		}
		if c.traceID != "" {
			t.Fatalf("上游收到了内部追踪头: %s", c.traceID)
		}
		if strings.Contains(string(c.body), "VerySecretSignatureValue") && c.path != "/v1/chat/completions" {
			t.Fatal("非预期请求")
		}
	}
	logs := logBuf.String()
	for _, secret := range []string{"VerySecretSignatureValue", "SuperPrivateCookie123", "local-test-key", "upstream-secret-key", "downstream_session"} {
		if strings.Contains(logs, secret) {
			t.Fatalf("日志泄露敏感信息 %q: %s", secret, logs)
		}
	}
}

func TestMediaProxyDownstreamCancellationReleasesResources(t *testing.T) {
	started := make(chan struct{}, 1)
	releaseSrv := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/chat/completions" {
			_, _ = io.Copy(io.Discard, r.Body)
			started <- struct{}{}
			select {
			case <-r.Context().Done():
				return
			case <-releaseSrv:
				return
			case <-time.After(5 * time.Second):
				_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"late"}}]}`)
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	defer close(releaseSrv)

	cfg := mediaReproConfig(t, srv.URL, `{"image_generation":"chat_completions","profile":"flow"}`, "")
	env := newTestEnv(t, cfg, Options{})
	useRealUpstreamClient(t, env)
	spy := installSpyPool(env)

	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodPost, "http://testserver/v1/images/generations", strings.NewReader(`{"model":"flow-banana-3","prompt":"cat"}`)).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer local-test-key")
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		env.handler.Handle(rec, req, "images/generations")
	}()

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("上游未收到请求")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("下游取消后处理器未及时释放返回")
	}
	if spy.markFailure.Load() != 0 {
		t.Fatal("客户端取消不应惩罚上游 key")
	}
	if spy.acquires.Load() != spy.releases.Load() {
		t.Fatalf("并发槽位未归还: acquires=%d releases=%d", spy.acquires.Load(), spy.releases.Load())
	}
}

func TestMediaProxyRouteTraceShowsAdapterChain(t *testing.T) {
	srv, _, _ := chatOnlyUpstream(t, func(model string, _ map[string]any) string {
		return `{"choices":[{"message":{"content":"![img](https://cdn.example.test/t.png?sig=abc)"}}]}`
	})
	cfg := mediaReproConfig(t, srv.URL, `{"image_generation":"chat_completions","profile":"flow"}`, "")
	cfg.RouteTrace.Enabled = true
	cfg.RouteTrace.RetentionHours = 1
	store := routetrace.New(t.TempDir())
	store.Start(true)
	t.Cleanup(func() { _ = store.Close() })
	// Store 后台异步打开 SQLite：先等待其可用，避免首个请求因未就绪被丢弃。
	subjectFull := routetrace.Subject{Type: routetrace.OwnerFull, Credential: "local-test-key"}
	warmDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(warmDeadline) {
		if c := store.Begin(subjectFull, 1); c != nil {
			c.Finish("failed", routetrace.Final{})
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	env := newTestEnv(t, cfg, Options{RouteTraces: store})
	useRealUpstreamClient(t, env)

	req := httptest.NewRequest(http.MethodPost, "http://testserver/v1/images/generations", strings.NewReader(`{"model":"flow-banana-3","prompt":"cat"}`))
	req.Header.Set("Authorization", "Bearer local-test-key")
	rec := httptest.NewRecorder()
	env.handler.HandleHTTP(rec, req, "images/generations")
	if rec.Code != 200 {
		t.Fatalf("状态码 = %d: %s", rec.Code, rec.Body.String())
	}
	traceID := rec.Header().Get(traceHeader)
	if traceID == "" {
		t.Fatal("响应应带 X-AMKR-Request-ID")
	}

	subject := routetrace.Subject{Type: routetrace.OwnerFull, Credential: "local-test-key"}
	var docBytes []byte
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		b, err := store.Lookup(context.Background(), subject, traceID)
		if err == nil && len(b) > 0 {
			docBytes = b
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if len(docBytes) == 0 {
		t.Fatal("追踪记录未落盘")
	}
	text := string(docBytes)
	for _, want := range []string{`"adapter":"chat_completions"`, `"upstream_path":"/v1/chat/completions"`, `"downstream_path":"images/generations"`, `"protocol":"chat_completions"`} {
		if !strings.Contains(text, want) {
			t.Fatalf("追踪文档缺少 %s: %s", want, text)
		}
	}
	if strings.Contains(text, "sig=abc") {
		t.Fatalf("追踪文档不应包含签名 URL query: %s", text)
	}
}

func TestMediaProxyVideoParametersIdempotencyAndOwnership(t *testing.T) {
	var chatPayloads []map[string]any
	var mu sync.Mutex
	srvURL := ""
	srv3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/chat/completions" {
			b, _ := io.ReadAll(r.Body)
			var p map[string]any
			_ = json.Unmarshal(b, &p)
			mu.Lock()
			chatPayloads = append(chatPayloads, p)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"choices":[{"message":{"content":"<video src='%s/tmp/clip.mp4?token=SecretTok' controls></video>"}}]}`, srvURL)
			return
		}
		if r.URL.Path == "/tmp/clip.mp4" {
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = w.Write([]byte{0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm', 0, 0, 0, 0, 'i', 's', 'o', 'm'})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv3.Close()
	srvURL = srv3.URL

	raw := fmt.Sprintf(`{
		"config_version": 4, "local_api_key": "local-test-key", "request_timeout": 20,
		"providers": {"vp": {
			"base_url": %q, "media_adapter": {"video_generation": "chat_completions", "profile": "flow", "video_task_mode": "default"},
			"keys": {"vk": {"api_key": "upstream-secret-key", "enabled": true}}
		}},
		"models": {"vid": {"targets": [{"provider": "vp", "key": "vk", "upstream_model": "omni-1.2-flash"}]}},
		"access_keys": {
			"ak-one": {"name":"A1", "key": "amkr_ak_one", "enabled": true, "models": ["vid"], "providers": ["vp"]},
			"ak-two": {"name":"A2", "key": "amkr_ak_two", "enabled": true, "models": ["vid"], "providers": ["vp"]}
		},
		"workspaces": {
			"w1": {"inference_key": "amkr_ik_w1", "models": ["vid"]},
			"w2": {"inference_key": "amkr_ik_w2", "models": ["vid"]}
		}
	}`, srv3.URL)
	cfg, err := config.FromDict(mustParseCanonical(t, raw))
	if err != nil {
		t.Fatal(err)
	}
	cfg.MetricsDBPath = t.TempDir() + "/metrics.db"
	env := newTestEnv(t, cfg, Options{})
	useRealUpstreamClient(t, env)

	doReq := func(method, path, token, body string, extra map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://testserver/v1/"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		for k, v := range extra {
			req.Header.Set(k, v)
		}
		cleanPath := path
		if idx := strings.IndexByte(cleanPath, '?'); idx >= 0 {
			cleanPath = cleanPath[:idx]
		}
		rec := httptest.NewRecorder()
		env.handler.Handle(rec, req, cleanPath)
		return rec
	}

	// 1) 非法视频参数 400 且零上游调用。
	for _, bad := range []string{
		`{"model":"vid","prompt":"x","seconds":1}`,
		`{"model":"vid","prompt":"x","resolution":"4k"}`,
		`{"model":"vid","prompt":"x","negative_prompt":"bad"}`,
		`{"model":"vid","prompt":"x","enable_audio":false}`,
	} {
		rec := doReq(http.MethodPost, "videos", "local-test-key", bad, nil)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("非法视频参数应 400: %s -> %d %s", bad, rec.Code, rec.Body.String())
		}
	}
	mu.Lock()
	if len(chatPayloads) != 0 {
		t.Fatalf("参数拒绝不应调用上游: %d", len(chatPayloads))
	}
	mu.Unlock()

	// 2) wait=true 同步等待完成，随后 content 下载返回视频字节，查询不重复生成。
	recSync := doReq(http.MethodPost, "videos?wait=true", "amkr_ak_one", `{"model":"vid","prompt":"小猫","seconds":4,"size":"1280x720"}`, nil)
	if recSync.Code != http.StatusOK {
		t.Fatalf("wait=true 同步视频失败: %d %s", recSync.Code, recSync.Body.String())
	}
	// 注意 env.request 直接调用 handler.Handle 不会解析 r.URL 之外内容？httptest.NewRequest 会设置 r.URL.RawQuery="wait=true"。
	var syncTask map[string]any
	_ = json.Unmarshal(recSync.Body.Bytes(), &syncTask)
	if syncTask["status"] != "completed" || !strings.Contains(syncTask["url"].(string), "/content") {
		t.Fatalf("同步完成响应不符: %s", recSync.Body.String())
	}
	taskID := syncTask["id"].(string)
	if !strings.HasPrefix(taskID, "video_amkr_") {
		t.Fatalf("任务 ID 前缀错误: %s", taskID)
	}
	mu.Lock()
	chatCountAfterSync := len(chatPayloads)
	mu.Unlock()
	if chatCountAfterSync != 1 {
		t.Fatalf("同步视频只应有 1 次上游生成，实得 %d", chatCountAfterSync)
	}

	// 权限隔离：ak-two、w1 推理 key 读取 ak-one 的任务一律 404；未认证 401；本人和本地主凭据 200。
	for _, tc := range []struct {
		token string
		want  int
	}{
		{"amkr_ak_two", http.StatusNotFound},
		{"amkr_ik_w1", http.StatusNotFound},
		{"wrong-token", http.StatusUnauthorized},
		{"amkr_ak_one", http.StatusOK},
		{"local-test-key", http.StatusOK},
	} {
		got := doReq(http.MethodGet, "videos/"+taskID, tc.token, "", nil)
		if got.Code != tc.want {
			t.Fatalf("token=%s 查询状态 = %d，期望 %d: %s", tc.token, got.Code, tc.want, got.Body.String())
		}
		gotC := doReq(http.MethodGet, "videos/"+taskID+"/content", tc.token, "", nil)
		if gotC.Code != tc.want && !(tc.want == 404 && gotC.Code == 404) {
			t.Fatalf("token=%s 下载内容状态 = %d，期望 %d", tc.token, gotC.Code, tc.want)
		}
	}
	// content 响应安全头与字节校验。
	contentRec := doReq(http.MethodGet, "videos/"+taskID+"/content", "amkr_ak_one", "", nil)
	if contentRec.Header().Get("Content-Type") != "video/mp4" || contentRec.Header().Get("X-Content-Type-Options") != "nosniff" || contentRec.Body.Len() == 0 {
		t.Fatalf("视频内容响应头/字节错误: %v len=%d", contentRec.Header(), contentRec.Body.Len())
	}

	// 查询权限被撤销（AccessKey 模型清单移除）后再次查询 -> 403；停用 -> 403。
	for i := range cfg.AccessKeys {
		if cfg.AccessKeys[i].ID == "ak-one" {
			cfg.AccessKeys[i].Models = []string{"other-model"}
		}
	}
	if got := doReq(http.MethodGet, "videos/"+taskID, "amkr_ak_one", "", nil); got.Code != http.StatusForbidden {
		t.Fatalf("AccessKey 失去模型权限后查询应 403，实得 %d", got.Code)
	}
	for i := range cfg.AccessKeys {
		if cfg.AccessKeys[i].ID == "ak-one" {
			cfg.AccessKeys[i].Models = []string{"vid"}
			cfg.AccessKeys[i].Enabled = false
		}
	}
	if got := doReq(http.MethodGet, "videos/"+taskID, "amkr_ak_one", "", nil); got.Code != http.StatusForbidden {
		t.Fatalf("AccessKey 停用后查询应 403，实得 %d", got.Code)
	}
	// 恢复以便后续使用（不影响）。
	for i := range cfg.AccessKeys {
		if cfg.AccessKeys[i].ID == "ak-one" {
			cfg.AccessKeys[i].Enabled = true
		}
	}

	// 3) 幂等键：相同 Idempotency-Key + 相同请求体多次并发提交只产生一个任务和一次上游调用。
	// 先记录当前生成指标数。
	env.metrics.take() // 清空前面用例的指标
	mu.Lock()
	beforeChat := len(chatPayloads)
	mu.Unlock()

	const parallel = 6
	ids := make([]string, parallel)
	var wg sync.WaitGroup
	for i := 0; i < parallel; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			r := doReq(http.MethodPost, "videos/generations", "local-test-key",
				`{"model":"vid","prompt":"并发幂等猫","seconds":5,"size":"1280x720"}`, map[string]string{"Idempotency-Key": "order-123"})
			var m map[string]any
			_ = json.Unmarshal(r.Body.Bytes(), &m)
			if id, ok := m["id"].(string); ok {
				ids[idx] = id
			} else {
				t.Errorf("幂等提交失败: %d %s", r.Code, r.Body.String())
			}
		}(i)
	}
	wg.Wait()
	for i := 1; i < parallel; i++ {
		if ids[i] != ids[0] || ids[0] == "" {
			t.Fatalf("并发幂等产生了多个任务 ID: %v", ids)
		}
	}
	// 同 key 不同 body -> 409。
	conflictRec := doReq(http.MethodPost, "videos", "local-test-key", `{"model":"vid","prompt":"另一个提示词","seconds":5}`, map[string]string{"Idempotency-Key": "order-123"})
	if conflictRec.Code != http.StatusConflict {
		t.Fatalf("同 Idempotency-Key 不同请求应 409: %d %s", conflictRec.Code, conflictRec.Body.String())
	}

	// 等幂等任务完成，反复轮询下载。
	waitDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(waitDeadline) {
		r := doReq(http.MethodGet, "videos/"+ids[0], "local-test-key", "", nil)
		if strings.Contains(r.Body.String(), `"status":"completed"`) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	for i := 0; i < 5; i++ {
		_ = doReq(http.MethodGet, "videos/"+ids[0], "local-test-key", "", nil)
		_ = doReq(http.MethodGet, "videos/"+ids[0]+"/content", "local-test-key", "", nil)
	}

	mu.Lock()
	chatDelta := len(chatPayloads) - beforeChat
	mu.Unlock()
	if chatDelta != 1 {
		t.Fatalf("并发幂等视频只应产生 1 次上游 Chat 生成，实得 %d", chatDelta)
	}
	// 视频生成只记录 worker 的一条逻辑生成指标；提交/轮询/下载均为 0 指标。
	genRecords := env.metrics.take()
	if len(genRecords) != 1 || genRecords[0].MediaTaskID != ids[0] {
		t.Fatalf("视频生成指标应恰好 1 条且关联 task_id=%s，实得 %+v", ids[0], genRecords)
	}

	// 4) 视频参数映射核对（检查 chatPayloads 第一条 generationConfig 与 model）。
	mu.Lock()
	p0 := chatPayloads[0]
	mu.Unlock()
	if p0["model"] != "omni-1.2-flash" || p0["stream"] != false {
		t.Fatalf("上游 model/stream 错误: %+v", p0)
	}
	gc := p0["generationConfig"].(map[string]any)
	if gc["videoConfig"].(map[string]any)["durationSeconds"] != float64(4) || gc["imageConfig"].(map[string]any)["aspectRatio"] != "16:9" {
		t.Fatalf("视频参数映射未按上游源码传递: %v", gc)
	}

	// 5) 任务过期：直接通过 manager 提交一个成品 TTL 极短的任务，过期后 /content 返回 410，/status 仍可查但无 url。
	vidKeyName := ""
	for _, mc := range cfg.Models {
		if mc.ID == "vid" && len(mc.Keys) > 0 {
			vidKeyName = mc.Keys[0].Name
		}
	}
	mgr := env.handler.mediaTasks
	expTask, _, err := mgr.Submit(mediataskSubmitForProxyTest("vid", vidKeyName))
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		got, _ := mgr.Get(expTask.ID)
		if got != nil && got.Status == "completed" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	time.Sleep(120 * time.Millisecond)
	rExpired := doReq(http.MethodGet, "videos/"+expTask.ID+"/content", "local-test-key", "", nil)
	if rExpired.Code != http.StatusGone {
		t.Fatalf("成品过期后下载应 410，实得 %d %s", rExpired.Code, rExpired.Body.String())
	}
}

func mediataskSubmitForProxyTest(model, keyName string) mediatask.SubmitInput {
	return mediatask.SubmitInput{
		Model: model, RequestedModelName: model, ResolvedModelID: model, RoutePath: "videos",
		RequestedKeyName: keyName, Workspace: "default", CallerType: "local", OwnerID: "local",
		PayloadJSON:    []byte(`{"prompt":"expires quickly"}`),
		TimeoutSeconds: 5, ResultTTLSeconds: 0.1, TaskTTLSeconds: 60,
	}
}

func mustMediaCfg(t *testing.T, raw string) *mediaadapter.Config {
	t.Helper()
	cfg, err := mediaadapter.ParseConfig(mustParseCanonical(t, raw))
	if err != nil {
		t.Fatalf("解析 media_adapter 测试配置失败: %v", err)
	}
	return cfg
}

func TestMediaProxyUpstreamHTTPErrorMappingAndQueueFull(t *testing.T) {
	vsrvURL := ""
	statuses := []int{401, 429}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		mu := statuses[0]
		statuses = statuses[1:]
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(mu)
		_, _ = io.WriteString(w, `{"error":{"message":"upstream rejected at https://internal.example/check?token=HiddenSignature"}}`)
	}))
	defer srv.Close()

	cfg := mediaReproConfig(t, srv.URL, `{"image_generation":"chat_completions","profile":"flow"}`, "")
	env := newTestEnv(t, cfg, Options{})
	useRealUpstreamClient(t, env)

	r1 := env.request(http.MethodPost, "images/generations", `{"model":"flow-banana-3","prompt":"x"}`, nil)
	if r1.Code != http.StatusUnauthorized || !strings.Contains(r1.Body.String(), "upstream_auth_failed") || strings.Contains(r1.Body.String(), "HiddenSignature") {
		t.Fatalf("上游 401 映射/脱敏错误: %d %s", r1.Code, r1.Body.String())
	}
	r2 := env.request(http.MethodPost, "images/generations", `{"model":"flow-banana-3","prompt":"x"}`, nil)
	if r2.Code != http.StatusTooManyRequests || !strings.Contains(r2.Body.String(), "upstream_rate_limited") || strings.Contains(r2.Body.String(), "HiddenSignature") {
		t.Fatalf("上游 429 映射/脱敏错误: %d %s", r2.Code, r2.Body.String())
	}
	if len(statuses) != 0 {
		t.Fatalf("401/429 不应触发重试导致多余上游调用，剩余脚本状态 %v", statuses)
	}
	env.metrics.take() // 清空已统计的指标，隔离下一组断言

	// 队列满映射：把 mediaTaskQueue 设为 1、worker 数为 1，上游阻塞首个生成请求后，第三个提交返回 429。
	videoStarted := make(chan struct{}, 1)
	releaseVideo := make(chan struct{})
	vsrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/chat/completions" {
			select {
			case videoStarted <- struct{}{}:
			default:
			}
			<-releaseVideo
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"choices":[{"message":{"content":"<video src='%s/tmp/v.mp4'></video>"}}]}`, vsrvURL)
			return
		}
		if r.URL.Path == "/tmp/v.mp4" {
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = w.Write([]byte{0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm', 0, 0, 0, 0, 'i', 's', 'o', 'm'})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer vsrv.Close()
	vsrvURL = vsrv.URL

	vcfg := mediaReproConfig(t, vsrv.URL, `{"video_generation":"chat_completions","profile":"flow"}`, "")
	env2 := newTestEnv(t, vcfg, Options{MediaTaskWorkers: 1, MediaTaskQueueCapacity: 1})
	useRealUpstreamClient(t, env2)

	submitAsync := func() *httptest.ResponseRecorder {
		return env2.request(http.MethodPost, "videos", `{"model":"flow-omni-1.2-flash","prompt":"v","seconds":4}`, nil)
	}
	rFirst := submitAsync()
	if rFirst.Code != http.StatusOK {
		t.Fatalf("首个视频任务提交失败: %d %s", rFirst.Code, rFirst.Body.String())
	}
	select {
	case <-videoStarted:
	case <-time.After(3 * time.Second):
		close(releaseVideo)
		t.Fatal("后台 worker 未开始执行首个任务")
	}
	rSecond := submitAsync()
	if rSecond.Code != http.StatusOK {
		close(releaseVideo)
		t.Fatalf("队列内任务提交失败: %d %s", rSecond.Code, rSecond.Body.String())
	}
	rThird := submitAsync()
	close(releaseVideo)
	if rThird.Code != http.StatusTooManyRequests || !strings.Contains(rThird.Body.String(), "task_queue_full") {
		t.Fatalf("队列满时应返回 429 task_queue_full: %d %s", rThird.Code, rThird.Body.String())
	}
}
