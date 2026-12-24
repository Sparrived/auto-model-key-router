package server

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/Sparrived/auto-model-key-router/internal/config"
)

func sleepShort() { time.Sleep(25 * time.Millisecond) }

type e2eUpstreamCall struct {
	path          string
	authorization string
	body          []byte
	contentType   string
}

func TestServerMediaAdapterManagementHotReloadStatsAndPermissions(t *testing.T) {
	pngBytes := func() []byte {
		var b bytes.Buffer
		_ = png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 2, 2)))
		return b.Bytes()
	}()

	var mu sync.Mutex
	var calls []e2eUpstreamCall
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		calls = append(calls, e2eUpstreamCall{path: r.URL.Path, authorization: r.Header.Get("Authorization"), body: body, contentType: r.Header.Get("Content-Type")})
		mu.Unlock()

		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/chat/completions":
			if r.Header.Get("Authorization") != "Bearer upstream-secret-key" {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, `{"error":{"message":"bad key"}}`)
				return
			}
			if strings.Contains(string(body), `"omni-1.2-flash"`) {
				_, _ = fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","content":"<video src='%s/tmp/clip.mp4' controls></video>"}}]}`, "http://"+r.Host)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"![Generated Image](https://cdn.example.test/e2e.png?sig=abc%2B1)"}}]}`)
		case r.Method == http.MethodGet && r.URL.Path == "/tmp/clip.mp4":
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = w.Write([]byte{0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm', 0, 0, 0, 0, 'i', 's', 'o', 'm'})
		default:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"detail":"Not Found"}`)
		}
	}))
	defer upstreamSrv.Close()

	configText := fmt.Sprintf(`{
  "config_version": 4, "host": "127.0.0.1", "port": 8000,
  "request_timeout": 20, "stream_first_byte_timeout": 30, "stream_idle_timeout": 60,
  "max_retries": 2, "key_failure_threshold": 1, "key_cooldown_seconds": 60,
  "endpoint_capabilities_path": "<CAP>", "metrics_db_path": "<DB>", "log_file_path": "<LOG>",
  "local_api_key": "local-key", "ops_enabled": false, "webui_enabled": false,
  "providers": {
    "flow-p": {
      "base_url": %q,
      "keys": {"main": {"api_key": "upstream-secret-key", "enabled": true}}
    }
  },
  "models": {
    "flow-banana-3": {"targets": [{"provider": "flow-p", "key": "main", "upstream_model": "nano-banana-3"}]},
    "flow-omni-1.2-flash": {"targets": [{"provider": "flow-p", "key": "main", "upstream_model": "omni-1.2-flash"}]},
    "other-model": {"targets": [{"provider": "flow-p", "key": "main", "upstream_model": "other-up"}]}
  },
  "access_keys": {
    "ak-allowed": {"name": "允许", "key": "amkr_ak_allowed", "enabled": true, "models": ["flow-banana-3", "flow-omni-1.2-flash"], "providers": ["flow-p"]},
    "ak-other": {"name": "其他", "key": "amkr_ak_other", "enabled": true, "models": ["other-model"], "providers": ["flow-p"]}
  }
}`, upstreamSrv.URL)

	app := newTestAppWith(t, t.TempDir(), appFixture{configText: configText})

	send := func(method, path, auth string, body []byte, contentType string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewReader(body))
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		rec := httptest.NewRecorder()
		app.Handler().ServeHTTP(rec, req)
		return rec
	}
	getRevision := func() string {
		rec := send(http.MethodGet, "/api/providers", fullAuthorization, nil, "")
		var body struct {
			ConfigRevision string `json:"config_revision"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.ConfigRevision == "" {
			t.Fatalf("获取 config_revision 失败: %s", rec.Body.String())
		}
		return body.ConfigRevision
	}
	chatCallCount := func() int {
		mu.Lock()
		defer mu.Unlock()
		n := 0
		for _, c := range calls {
			if c.path == "/v1/chat/completions" {
				n++
			}
		}
		return n
	}

	// 1) 未启用适配前：客户端请求 /v1/images/edits 被原样转发到上游 /v1/images/edits 并收到 404（线上故障基线）。
	r0 := send(http.MethodPost, "/v1/images/edits", "Bearer amkr_ak_allowed", []byte(`{"model":"flow-banana-3","prompt":"画猫"}`), "application/json")
	if r0.Code != http.StatusNotFound || chatCallCount() != 0 {
		t.Fatalf("基线预期上游原生 404，实得 %d chatCalls=%d", r0.Code, chatCallCount())
	}

	// 2) 通过管理 API 保存 provider.media_adapter -> 热更新立即生效，无需重启。
	rev := getRevision()
	putProv := send(http.MethodPut, "/api/providers/flow-p", fullAuthorization,
		[]byte(`{"config_revision":"`+rev+`","media_adapter":{"image_generation":"chat_completions","image_edit":"chat_completions","video_generation":"chat_completions","profile":"flow","response_parser":"auto"}}`), "application/json")
	if putProv.Code != http.StatusOK {
		t.Fatalf("保存 provider.media_adapter 失败: %d %s", putProv.Code, putProv.Body.String())
	}

	// multipart 图片编辑：图片字段在 model 字段之前。
	var mpBuf bytes.Buffer
	mpw := multipart.NewWriter(&mpBuf)
	fw, _ := mpw.CreateFormFile("image", "ref.png")
	_, _ = fw.Write(pngBytes)
	_ = mpw.WriteField("prompt", "把圆形改成猫")
	_ = mpw.WriteField("size", "1024x1024")
	_ = mpw.WriteField("response_format", "url")
	_ = mpw.WriteField("model", "flow-banana-3")
	_ = mpw.Close()

	r1 := send(http.MethodPost, "/v1/images/edits", "Bearer amkr_ak_allowed", mpBuf.Bytes(), mpw.FormDataContentType())
	if r1.Code != http.StatusOK || !strings.Contains(r1.Body.String(), `"url":"https://cdn.example.test/e2e.png?sig=abc%2B1"`) {
		t.Fatalf("启用适配后图片编辑应成功返回 Images JSON: %d %s", r1.Code, r1.Body.String())
	}
	if chatCallCount() != 1 {
		t.Fatalf("图片编辑应只调用一次上游 chat，实得 %d", chatCallCount())
	}
	mu.Lock()
	lastChat := calls[len(calls)-1]
	mu.Unlock()
	if lastChat.path != "/v1/chat/completions" || strings.Contains(string(lastChat.body), "flow-banana-3") || !strings.Contains(string(lastChat.body), "nano-banana-3") {
		t.Fatalf("上游请求模型或路径错误: %s %s", lastChat.path, lastChat.body)
	}

	// 2b) 校验 SQLite 指标：request_metrics 主行 + request_shape.api_format + request_media + billing 图片张数。
	metricsDBPath := app.Manager().Current().Config.MetricsDBPath
	db, err := sql.Open("sqlite", metricsDBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	var modelID, reqModelID, upModelID, providerID, apiFormat, mediaAdapter, upPath string
	var success int
	if err := db.QueryRow(`
		SELECT m.model_id, m.requested_model_id, m.upstream_model_id, m.provider_id, m.success,
		       s.api_format, rm.adapter, rm.upstream_path
		FROM request_metrics m
		JOIN request_shape s ON s.request_id = m.id
		JOIN request_media rm ON rm.request_id = m.id
		WHERE s.api_format = 'images/edits'
		ORDER BY m.id DESC LIMIT 1`).Scan(&modelID, &reqModelID, &upModelID, &providerID, &success, &apiFormat, &mediaAdapter, &upPath); err != nil {
		t.Fatalf("查询 request_media 失败: %v", err)
	}
	if modelID != "flow-banana-3" || reqModelID != "flow-banana-3" || upModelID != "nano-banana-3" || providerID != "flow-p" || success != 1 || mediaAdapter != "chat_completions" || upPath != "/v1/chat/completions" {
		t.Fatalf("统计维度不符: model=%s req=%s up=%s prov=%s succ=%d api=%s adapter=%s upPath=%s",
			modelID, reqModelID, upModelID, providerID, success, apiFormat, mediaAdapter, upPath)
	}
	var billingText string
	if err := db.QueryRow(`SELECT rb.billing_details FROM request_billing rb JOIN request_metrics m ON m.id=rb.request_id JOIN request_shape s ON s.request_id=m.id WHERE s.api_format='images/edits' ORDER BY m.id DESC LIMIT 1`).Scan(&billingText); err != nil {
		t.Fatalf("查询 request_billing 失败: %v", err)
	}
	if !strings.Contains(billingText, `"images":1`) {
		t.Fatalf("图片生成 billing_details 应记录 images=1（而非按普通文本计），实得 %s", billingText)
	}

	// 3) Access Key 模型权限不可绕过。
	beforeChat := chatCallCount()
	rForbidden := send(http.MethodPost, "/v1/images/generations", "Bearer amkr_ak_other", []byte(`{"model":"flow-banana-3","prompt":"x"}`), "application/json")
	if rForbidden.Code != http.StatusForbidden || chatCallCount() != beforeChat {
		t.Fatalf("越权模型请求应 403 且不触达上游: %d chatDelta=%d", rForbidden.Code, chatCallCount()-beforeChat)
	}

	// 4) 目标级覆盖 + 热更新：image_edit 显式 native 后编辑走原生（上游 404），generation 仍为 chat 转换（200）。
	rev = getRevision()
	putRoute := send(http.MethodPut, "/api/routes/flow-banana-3", fullAuthorization,
		[]byte(`{"config_revision":"`+rev+`","targets":[{"provider":"flow-p","key":"main","upstream_model":"nano-banana-3","media_adapter":{"image_edit":"native"}}]}`), "application/json")
	if putRoute.Code != http.StatusOK {
		t.Fatalf("保存目标覆盖失败: %d %s", putRoute.Code, putRoute.Body.String())
	}
	rEditNative := send(http.MethodPost, "/v1/images/edits", "Bearer amkr_ak_allowed", []byte(`{"model":"flow-banana-3","prompt":"x"}`), "application/json")
	if rEditNative.Code != http.StatusNotFound {
		t.Fatalf("目标 image_edit=native 后应恢复原生透传（上游 404），实得 %d %s", rEditNative.Code, rEditNative.Body.String())
	}
	rGenChat := send(http.MethodPost, "/v1/images/generations", "Bearer amkr_ak_allowed", []byte(`{"model":"flow-banana-3","prompt":"x"}`), "application/json")
	if rGenChat.Code != http.StatusOK {
		t.Fatalf("image_generation 未覆盖仍应继承供应商 chat 转换: %d %s", rGenChat.Code, rGenChat.Body.String())
	}

	// 5) 保存非法配置被明确拒绝，且此前生效配置不受影响。
	revBad := getRevision()
	badSave := send(http.MethodPut, "/api/providers/flow-p", fullAuthorization,
		[]byte(`{"config_revision":"`+revBad+`","media_adapter":{"image_generation":"bogus"}}`), "application/json")
	if badSave.Code < 400 || badSave.Code >= 500 {
		t.Fatalf("非法枚举保存应 4xx: %d", badSave.Code)
	}
	rAfterBad := send(http.MethodPost, "/v1/images/generations", "Bearer amkr_ak_allowed", []byte(`{"model":"flow-banana-3","prompt":"x"}`), "application/json")
	if rAfterBad.Code != http.StatusOK {
		t.Fatalf("非法保存后原配置应继续有效: %d %s", rAfterBad.Code, rAfterBad.Body.String())
	}

	// 6) 视频 E2E：提交、轮询、内容下载、跨 AccessKey 隔离，模型生成只计一次。
	vidCreate := send(http.MethodPost, "/v1/videos/generations", "Bearer amkr_ak_allowed", []byte(`{"model":"flow-omni-1.2-flash","prompt":"猫在窗台","seconds":4,"size":"1280x720"}`), "application/json")
	if vidCreate.Code != http.StatusOK {
		t.Fatalf("视频提交失败: %d %s", vidCreate.Code, vidCreate.Body.String())
	}
	var created struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(vidCreate.Body.Bytes(), &created)
	if !strings.HasPrefix(created.ID, "video_amkr_") {
		t.Fatalf("视频任务 ID 不符: %s", vidCreate.Body.String())
	}
	if otherPoll := send(http.MethodGet, "/v1/videos/"+created.ID, "Bearer amkr_ak_other", nil, ""); otherPoll.Code != http.StatusNotFound {
		t.Fatalf("其他 AccessKey 轮询应 404，实得 %d", otherPoll.Code)
	}

	completed := false
	for i := 0; i < 200; i++ {
		poll := send(http.MethodGet, "/v1/videos/"+created.ID, "Bearer amkr_ak_allowed", nil, "")
		if poll.Code != http.StatusOK {
			t.Fatalf("轮询失败: %d %s", poll.Code, poll.Body.String())
		}
		if strings.Contains(poll.Body.String(), `"status":"completed"`) {
			completed = true
			break
		}
		// 让后台生成 HTTP 请求有机会推进
		sleepShort()
	}
	if !completed {
		t.Fatalf("视频任务未完成: %s", created.ID)
	}
	for i := 0; i < 5; i++ {
		_ = send(http.MethodGet, "/v1/videos/"+created.ID, "Bearer amkr_ak_allowed", nil, "")
	}
	dl := send(http.MethodGet, "/v1/videos/"+created.ID+"/content", "Bearer amkr_ak_allowed", nil, "")
	if dl.Code != http.StatusOK || dl.Header().Get("Content-Type") != "video/mp4" || dl.Body.Len() == 0 {
		t.Fatalf("视频内容下载失败: %d", dl.Code)
	}
	if otherDl := send(http.MethodGet, "/v1/videos/"+created.ID+"/content", "Bearer amkr_ak_other", nil, ""); otherDl.Code != http.StatusNotFound {
		t.Fatalf("其他 AccessKey 下载应 404，实得 %d", otherDl.Code)
	}
	var taskMetricRows int
	if err := db.QueryRow(`SELECT COUNT(*) FROM request_media WHERE task_id = ?`, created.ID).Scan(&taskMetricRows); err != nil {
		t.Fatal(err)
	}
	if taskMetricRows != 1 {
		t.Fatalf("视频任务提交+多次轮询+下载只能对应 1 条生成指标，实得 %d", taskMetricRows)
	}

	// 重启 App 后再查询已完成任务记录与成品仍可读取（任务与成品持久化验证），且 in_progress 不重复提交。
	if err := app.Close(); err != nil {
		t.Fatalf("第一次关闭 App 失败: %v", err)
	}
	reloadedCfg, err := config.Load(app.configPath)
	if err != nil {
		t.Fatal(err)
	}
	app2, err := New(Options{ConfigPath: app.configPath, Config: reloadedCfg, Version: testVersion})
	if err != nil {
		t.Fatalf("第二次启动 App 失败: %v", err)
	}
	defer app2.Close()

	send2 := func(method, path, auth string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("Authorization", auth)
		rec := httptest.NewRecorder()
		app2.Handler().ServeHTTP(rec, req)
		return rec
	}
	pollAfterRestart := send2(http.MethodGet, "/v1/videos/"+created.ID, "Bearer amkr_ak_allowed")
	if pollAfterRestart.Code != http.StatusOK || !strings.Contains(pollAfterRestart.Body.String(), `"status":"completed"`) {
		t.Fatalf("重启后任务记录应保留: %d %s", pollAfterRestart.Code, pollAfterRestart.Body.String())
	}
	dlAfterRestart := send2(http.MethodGet, "/v1/videos/"+created.ID+"/content", "Bearer amkr_ak_allowed")
	if dlAfterRestart.Code != http.StatusOK || dlAfterRestart.Body.Len() == 0 {
		t.Fatalf("重启后成品内容应可读取: %d", dlAfterRestart.Code)
	}
	// 重启后再次下载不增加生成指标。
	db2, _ := sql.Open("sqlite", metricsDBPath)
	defer db2.Close()
	var rowsAfterRestart int
	_ = db2.QueryRow(`SELECT COUNT(*) FROM request_media WHERE task_id = ?`, created.ID).Scan(&rowsAfterRestart)
	if rowsAfterRestart != 1 {
		t.Fatalf("重启后查询/下载不得新增生成指标，实得 %d", rowsAfterRestart)
	}
}
