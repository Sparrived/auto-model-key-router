package proxy

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Sparrived/auto-model-key-router/internal/canonical"
	"github.com/Sparrived/auto-model-key-router/internal/config"
	"github.com/Sparrived/auto-model-key-router/internal/endpoint"
	"github.com/Sparrived/auto-model-key-router/internal/keypool"
	"github.com/Sparrived/auto-model-key-router/internal/mediaadapter"
	"github.com/Sparrived/auto-model-key-router/internal/mediatask"
	"github.com/Sparrived/auto-model-key-router/internal/proxysupport"
	"github.com/Sparrived/auto-model-key-router/internal/routetrace"
	"github.com/Sparrived/auto-model-key-router/internal/runtime"
	"github.com/Sparrived/auto-model-key-router/internal/upstream"
)

// maxChatMediaResponseBytes 限制转换上游返回的 Chat JSON 体大小（容纳多张大图 Base64，但拒绝无界读入）。
const maxChatMediaResponseBytes = 128 << 20

type mediaObsFields struct {
	adapted        bool
	adapter        string
	profile        string
	upstreamPath   string
	upstreamStatus *int
	errorStage     string
	downloadMS     int64
	taskID         string
}

func isAdaptableMediaPath(path string) bool {
	switch strings.Trim(path, "/") {
	case "images/generations", "images/edits", "videos", "videos/generations":
		return true
	default:
		return false
	}
}

func isLocalVideoTaskPath(path string) bool {
	return strings.HasPrefix(path, "videos/"+mediatask.IDPrefix)
}

func (h *Handler) mediaFetcher() *mediaadapter.SafeFetcher {
	h.mediaFetcherOnce.Do(func() {
		if h.mediaFetcherInst == nil {
			h.mediaFetcherInst = mediaadapter.NewSafeFetcher()
		}
	})
	return h.mediaFetcherInst
}

// CloseMediaTasks 停止本地异步视频任务 worker、关闭任务存储与长耗时上游客户端空闲连接。
// 幂等；应在 RuntimeManager.Close() 之前调用，避免 worker 持有租约导致关停阻塞。
func (h *Handler) CloseMediaTasks() {
	h.mediaTaskMu.Lock()
	mgr := h.mediaTasks
	h.mediaTasks = nil
	h.mediaTasksClosed = true
	lc := h.longClient
	h.longClient = nil
	h.mediaTaskMu.Unlock()

	if mgr != nil {
		_ = mgr.Close()
	}
	if lc != nil {
		if closer, ok := lc.(interface{ CloseIdleConnections() }); ok {
			closer.CloseIdleConnections()
		}
	}
	if h.mediaFetcherInst != nil {
		h.mediaFetcherInst.CloseIdleConnections()
	}
}

func (h *Handler) getOrCreateMediaTasks(cfg *config.RouterConfig) (*mediatask.Manager, error) {
	h.mediaTaskMu.Lock()
	defer h.mediaTaskMu.Unlock()
	if h.mediaTasks != nil {
		return h.mediaTasks, nil
	}
	if h.mediaTasksClosed {
		return nil, errors.New("媒体任务管理器已关闭")
	}
	dir := h.mediaTaskDir
	if dir == "" && cfg != nil && cfg.MetricsDBPath != "" {
		dir = filepath.Join(filepath.Dir(cfg.MetricsDBPath), "media-tasks")
	}
	workers := h.mediaTaskWorkers
	if workers <= 0 {
		workers = 2
	}
	queueCap := h.mediaTaskQueue
	if queueCap <= 0 {
		queueCap = 128
	}
	mgr, err := mediatask.New(mediatask.Options{
		Dir:           dir,
		Workers:       workers,
		QueueCapacity: queueCap,
		Executor:      mediatask.ExecutorFunc(h.executeVideoMediaTask),
		Logger:        h.logger,
	})
	if err != nil {
		return nil, err
	}
	h.mediaTasks = mgr
	return mgr, nil
}

// longUpstreamClient 返回不受全局 60s request_timeout 限制的视频上游客户端（受任务超时约束）。
// 测试注入的非 *upstream.Client 接缝原样复用，保证本地 httptest/脚本客户端行为可预测。
func (h *Handler) longUpstreamClient(resources *runtime.RuntimeResources, timeout time.Duration) UpstreamClient {
	base := upstreamClientOf(resources)
	if _, isUpstreamClient := base.(*upstream.Client); !isUpstreamClient && base != nil {
		return base
	}
	if timeout <= 0 {
		timeout = 30 * time.Minute
	}
	h.mediaTaskMu.Lock()
	defer h.mediaTaskMu.Unlock()
	if h.longClient != nil && h.longClientWindow == timeout {
		return h.longClient
	}
	var client UpstreamClient
	if h.longClientFn != nil {
		client = h.longClientFn(timeout)
	} else {
		client = upstream.New(upstream.Config{RequestTimeout: timeout, FirstByteTimeout: timeout})
	}
	if h.longClient != nil {
		if closer, ok := h.longClient.(interface{ CloseIdleConnections() }); ok {
			closer.CloseIdleConnections()
		}
	}
	h.longClient = client
	h.longClientWindow = timeout
	return client
}

func mediaErrorJSON(ae *mediaadapter.Error) *canonical.Value {
	return mediaErrorJSONWithTask(ae, "")
}

func mediaErrorJSONWithTask(ae *mediaadapter.Error, taskID string) *canonical.Value {
	if ae == nil {
		ae = mediaadapter.NewError(http.StatusBadGateway, "media_adapter_error", mediaadapter.StageUpstream, "媒体请求失败")
	}
	errType := "invalid_request_error"
	if ae.Status >= 500 {
		errType = "server_error"
	} else if ae.Status == http.StatusUnauthorized {
		errType = "authentication_error"
	}
	inner := canonical.NewObject()
	inner.SetKey("message", canonical.NewString(mediaadapter.SanitizeMessage(ae.Message)))
	inner.SetKey("type", canonical.NewString(errType))
	if ae.Code != "" {
		inner.SetKey("code", canonical.NewString(ae.Code))
	}
	if taskID != "" {
		inner.SetKey("task_id", canonical.NewString(taskID))
	}
	outer := canonical.NewObject()
	outer.SetKey("error", inner)
	return outer
}

func errorAttemptResult(ae *mediaadapter.Error, taskID string) *attemptResult {
	if ae == nil {
		ae = mediaadapter.NewError(http.StatusBadGateway, "media_adapter_error", mediaadapter.StageUpstream, "媒体请求失败")
	}
	if ae.Status < 100 || ae.Status > 599 {
		ae.Status = http.StatusBadGateway
	}
	return jsonResult(ae.Status, mediaErrorJSONWithTask(ae, taskID))
}

// mediaAdapterAttemptIfEnabled 在已选定实际 key（目标）之后、真正构建并发送上游请求之前调用。
//
// 只有「路径属于图片生成/编辑或视频创建」且「该目标生效协议为 chat_completions」时才接管；
// 其余请求直接返回 handled=false，走原有 executeAttempt 逻辑（零大 body 拷贝、零行为变化）。
func (h *Handler) mediaAdapterAttemptIfEnabled(c *RequestContext, key config.KeyConfig, upstreamModelID string) (attemptOutcome, bool) {
	if !isAdaptableMediaPath(c.Path) || c.Config == nil {
		return attemptOutcome{}, false
	}
	var providerMA *mediaadapter.Config
	if provider := c.Config.ProviderByID(key.Provider); provider != nil {
		providerMA = provider.MediaAdapter
	}
	if providerMA == nil && key.MediaAdapter == nil {
		return attemptOutcome{}, false
	}
	eff, err := mediaadapter.Resolve(providerMA, key.MediaAdapter)
	if err != nil {
		c.mediaNoFallback = true
		ae := mediaadapter.NewError(http.StatusBadRequest, "invalid_media_adapter_config", mediaadapter.StageConfig, "媒体适配配置无效：%s", err.Error())
		return attemptOutcome{response: errorAttemptResult(ae, "")}, true
	}
	if eff.ProtocolFor(c.Path) != mediaadapter.ProtocolChatCompletions {
		return attemptOutcome{}, false
	}

	// 一旦判定当前目标走 chat_completions 媒体适配，整个逻辑请求只做一次上游提交：
	// 不做跨 key / 跨模型故障转移，不在 404、超时、解析或下载失败后盲目重试，避免重复扣费。
	c.mediaNoFallback = true
	c.IsStream = false // 适配上游固定以 stream:false 调用 Chat，下游返回非流式媒体响应
	c.mediaObs = mediaObsFields{
		adapted: true, adapter: mediaadapter.ProtocolChatCompletions, profile: eff.Profile,
	}

	if c.Request.Method != http.MethodPost {
		ae := mediaadapter.NewError(http.StatusMethodNotAllowed, "method_not_allowed", mediaadapter.StageClientValidation, "媒体生成接口仅支持 POST")
		res := errorAttemptResult(ae, "")
		res.headers["Allow"] = http.MethodPost
		return attemptOutcome{response: res}, true
	}

	switch strings.Trim(c.Path, "/") {
	case "images/generations", "images/edits":
		return attemptOutcome{response: h.executeAdaptedImage(c, key, eff, upstreamModelID)}, true
	default:
		return attemptOutcome{response: h.submitOrRunAdaptedVideo(c, key, eff, upstreamModelID)}, true
	}
}

func newChatUpstreamRequest(ctx context.Context, chatURL, apiKey string, body []byte) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, chatURL, bytes.NewReader(body))
	if err != nil {
		// 不回显可能含 URL 凭据的解析错误。
		return nil, errors.New("上游地址无效")
	}
	// 全新头部集合：不带下游 Authorization / Cookie / Access Key / X-AMKR-*，Content-Length 由 Go 自动按 body 重算。
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Accept-Encoding", "identity")
	if err := validateUpstreamRequest(req); err != nil {
		return nil, err
	}
	return req, nil
}

func readChatResponseLimited(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return data, err
	}
	if int64(len(data)) > limit {
		return data, errors.New("上游媒体响应体超过大小上限")
	}
	return data, nil
}

type adaptedCallResult struct {
	Response   *http.Response
	Body       []byte
	UpstreamMS int64
	Err        error
	NotSent    bool
}

func (h *Handler) performAdaptedChatCall(c *RequestContext, client UpstreamClient, key config.KeyConfig, chatURL string, chatBody []byte) adaptedCallResult {
	ctx := contextOf(c.Request)
	if err := ctx.Err(); err != nil {
		return adaptedCallResult{NotSent: true, Err: err}
	}
	req, err := newChatUpstreamRequest(ctx, chatURL, key.APIKey, chatBody)
	if err != nil {
		return adaptedCallResult{NotSent: true, Err: err}
	}
	if c.upstreamCalls != nil && !c.upstreamCalls.take() {
		return adaptedCallResult{NotSent: true, Err: &upstreamCapError{message: c.upstreamCalls.exhaustedMessage()}}
	}
	if c.mediaObs.taskID == "" {
		if trace := activeRouteTrace(c.Request); trace != nil {
			trace.beginMediaSend(c, key, mediaadapter.ProtocolChatCompletions, c.mediaObs.upstreamPath)
		}
	}
	started := c.now()
	resp, sendErr := client.Do(req)
	if sendErr != nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		return adaptedCallResult{Response: resp, UpstreamMS: elapsedMS(started, c.now()), Err: sendErr}
	}
	if resp == nil || resp.Body == nil {
		return adaptedCallResult{Response: resp, UpstreamMS: elapsedMS(started, c.now()), Err: errors.New("上游返回空响应")}
	}
	h.observeUpstreamQuota(key, resp, started)
	content, readErr := readChatResponseLimited(resp.Body, maxChatMediaResponseBytes)
	_ = resp.Body.Close()
	upstreamMS := elapsedMS(started, c.now())
	if trace := activeRouteTrace(c.Request); trace != nil && c.mediaObs.taskID == "" {
		trace.received(c, resp.StatusCode)
	}
	if readErr != nil {
		return adaptedCallResult{Response: resp, Body: content, UpstreamMS: upstreamMS, Err: readErr}
	}
	return adaptedCallResult{Response: resp, Body: content, UpstreamMS: upstreamMS}
}

func chatUpstreamURL(c *RequestContext, key config.KeyConfig) (string, string) {
	routes := c.Config.UpstreamRoutesForBaseURL(key.BaseURL)
	chatPath := upstreamPathFor("chat/completions", nil, true, routes)
	full := proxysupport.JoinURL(key.BaseURL, chatPath)
	pathOnly := "/" + strings.TrimLeft(chatPath, "/")
	if u, err := url.Parse(full); err == nil && u.Path != "" {
		pathOnly = u.Path
	}
	return full, pathOnly
}

func (h *Handler) executeAdaptedImage(c *RequestContext, key config.KeyConfig, eff mediaadapter.EffectiveConfig, upstreamModelID string) attempt {
	buildOpts := mediaadapter.BuildOptions{
		Ctx:           contextOf(c.Request),
		Fetcher:       h.mediaFetcher(),
		Config:        eff,
		UpstreamModel: upstreamModelID,
		BaseURL:       key.BaseURL,
		InboundPath:   c.Path,
		ContentType:   c.Request.Header.Get("Content-Type"),
		RawBody:       c.OriginalRaw,
	}
	if !c.FlatPayload {
		buildOpts.Payload = c.Payload
	}
	prepared, aerr := mediaadapter.PrepareImageRequest(buildOpts)
	if aerr != nil {
		h.emitMediaTraceEvent(c, key, "media_adapter", "convert_request", "rejected", aerr.Stage, nil, nil)
		h.logger.Info("媒体适配请求未通过参数或能力校验，未发起上游生成",
			"downstream_path", "/v1/"+c.Path, "model_id", c.ModelID, "provider", key.Provider,
			"error_code", aerr.Code, "error_stage", aerr.Stage)
		return errorAttemptResult(aerr, "")
	}
	chatBody, err := prepared.ChatBody(upstreamModelID)
	if err != nil {
		ae := mediaadapter.NewError(http.StatusInternalServerError, "chat_build_failed", mediaadapter.StageConfig, "构造上游 Chat 请求失败")
		return errorAttemptResult(ae, "")
	}
	chatURL, chatPathOnly := chatUpstreamURL(c, key)
	c.mediaObs.upstreamPath = chatPathOnly

	h.emitMediaTraceEvent(c, key, "media_adapter", "convert_request", "converted", "", nil, nil)
	call := h.performAdaptedChatCall(c, upstreamClientOf(c.Runtime), key, chatURL, chatBody)
	return h.finishAdaptedImageCall(c, key, eff, prepared, call)
}

func (h *Handler) finishAdaptedImageCall(c *RequestContext, key config.KeyConfig, eff mediaadapter.EffectiveConfig, prepared *mediaadapter.PreparedMediaRequest, call adaptedCallResult) attempt {
	if call.Response != nil {
		upStatus := call.Response.StatusCode
		c.mediaObs.upstreamStatus = &upStatus
	}
	if call.Err != nil {
		// 区分“尚未进入 HTTP 客户端”与“已发起后传输失败/超时”。
		if call.NotSent {
			c.mediaObs.errorStage = mediaadapter.StageClientValidation
			h.recordAdaptedMetric(c, key, nil, nil, call.UpstreamMS, mediaadapter.StageClientValidation)
			ae := mediaadapter.NewError(http.StatusServiceUnavailable, "upstream_not_sent", mediaadapter.StageClientValidation, "上游媒体调用未发起：本地预算或请求校验未通过")
			h.emitMediaTraceEvent(c, key, "media_adapter", "upstream_sent", "not_sent", ae.Stage, nil, &call.UpstreamMS)
			return errorAttemptResult(ae, "")
		}
		if errors.Is(contextOf(c.Request).Err(), context.Canceled) || (contextOf(c.Request).Err() != nil && errors.Is(contextOf(c.Request).Err(), context.Canceled)) {
			c.mediaObs.errorStage = mediaadapter.StageCanceled
			h.recordAdaptedMetric(c, key, nil, nil, call.UpstreamMS, mediaadapter.StageCanceled)
			ae := mediaadapter.NewError(499, "request_canceled", mediaadapter.StageCanceled, "客户端已取消媒体请求")
			return errorAttemptResult(ae, "")
		}
		// 已提交上游后超时/传输错误：结果不确定，绝不重试、不切换备选模型，避免二次扣费。
		c.mediaObs.errorStage = mediaadapter.StageUpstream
		h.recordAdaptedMetric(c, key, nil, nil, call.UpstreamMS, mediaadapter.StageUpstream)
		if pool := c.pool(); pool != nil {
			pool.MarkFailure(c.ModelID, key.Name, nil, nil)
		}
		name, _ := classifyOutcome(call.Err)
		ae := mediaadapter.NewError(http.StatusBadGateway, "upstream_transport_error", mediaadapter.StageUpstream, "上游媒体生成请求未完成（%s）；已提交的结果状态不确定，为避免重复扣费未自动重试", name)
		h.emitMediaTraceEvent(c, key, "upstream_generation", "upstream_error", "failed", ae.Stage, nil, &call.UpstreamMS)
		return errorAttemptResult(ae, "")
	}

	resp := call.Response
	statusCode := resp.StatusCode

	if contextOf(c.Request).Err() != nil {
		c.mediaObs.errorStage = mediaadapter.StageCanceled
		h.recordAdaptedMetric(c, key, &statusCode, h.extractUsage(call.Body), call.UpstreamMS, mediaadapter.StageCanceled)
		ae := mediaadapter.NewError(499, "request_canceled", mediaadapter.StageCanceled, "客户端已取消媒体请求")
		return errorAttemptResult(ae, "")
	}

	if statusCode < 200 || statusCode >= 300 {
		ae := mediaadapter.UpstreamHTTPError(statusCode, call.Body)
		c.mediaObs.errorStage = ae.Stage
		h.recordAdaptedMetric(c, key, &ae.Status, h.extractUsage(call.Body), call.UpstreamMS, ae.Stage)
		h.recordKeyHealthFromResponse(c, key, statusCode, resp.Header, call.Body)
		h.emitMediaTraceEvent(c, key, "upstream_generation", "upstream_error", "failed", ae.Stage, &statusCode, &call.UpstreamMS)
		h.setMediaTraceFinal(c, key, &statusCode)
		h.logger.Warn("媒体适配上游生成失败", "downstream_path", "/v1/"+c.Path, "upstream_path", c.mediaObs.upstreamPath,
			"provider", key.Provider, "model_id", c.ModelID, "upstream_model", upstreamModelOr(c.ModelID, key.UpstreamModel),
			"upstream_status", statusCode, "error_stage", ae.Stage, "duration_ms", call.UpstreamMS)
		return errorAttemptResult(ae, "")
	}

	items, perr := mediaadapter.ParseImageResponse(call.Body, eff.ResponseParser)
	if perr != nil {
		// 上游 HTTP 200 但无有效图片：记录逻辑失败（状态 502），但对 key 健康中性（不冷却、不清除欠费记录）。
		c.mediaObs.errorStage = perr.Stage
		h.recordAdaptedMetric(c, key, &perr.Status, h.extractUsage(call.Body), call.UpstreamMS, perr.Stage)
		h.emitMediaTraceEvent(c, key, "media_parse", "parse_result", "failed", perr.Stage, &statusCode, &call.UpstreamMS)
		h.setMediaTraceFinal(c, key, &statusCode)
		return errorAttemptResult(perr, "")
	}

	outPolicy := mediaadapter.OutputFetchPolicyFor(eff, key.BaseURL, mediaadapter.FetchImage)
	body, downloadMS, rerr := mediaadapter.RenderImageResponse(
		contextOf(c.Request), items, prepared.ResponseFormat, prepared.OutputFormat,
		h.mediaFetcher(), outPolicy, c.now().Unix())
	c.mediaObs.downloadMS = downloadMS
	if rerr != nil {
		// 本地 b64_json 下载失败或 response_format=url 无存储支持：绝不误判为供应商 key 失效。
		c.mediaObs.errorStage = rerr.Stage
		h.recordAdaptedMetric(c, key, &rerr.Status, h.extractUsage(call.Body), call.UpstreamMS, rerr.Stage)
		h.emitMediaTraceEvent(c, key, "media_download", "download_media", "failed", rerr.Stage, &statusCode, &call.UpstreamMS)
		h.setMediaTraceFinal(c, key, &statusCode)
		return errorAttemptResult(rerr, "")
	}

	c.mediaObs.errorStage = ""
	usage := billingUsage(h.extractUsage(call.Body), parseJSONOrNil(body), c.Path)
	okStatus := http.StatusOK
	h.recordMetric(c, key, MetricRecord{
		StatusCode: &okStatus, Usage: usage, Failed: false,
		DurationMS: call.UpstreamMS, FirstTokenMS: call.UpstreamMS,
	})
	h.recordKeyHealthFromResponse(c, key, statusCode, resp.Header, call.Body)
	h.emitMediaTraceEvent(c, key, "media_response", "render_response", "completed", "", &statusCode, &call.UpstreamMS)
	h.setMediaTraceFinal(c, key, &statusCode)
	return &attemptResult{status: http.StatusOK, headers: map[string]string{}, body: body, isJSON: true}
}

// recordAdaptedMetric 记录一次已发送上游调用或任务执行失败的最终逻辑结果指标（恰好一行）。
// 是否回写 key 健康由调用方按上游真实状态码另行决定（本地解析/下载/取消失败保持中性）。
func (h *Handler) recordAdaptedMetric(c *RequestContext, key config.KeyConfig, finalStatus *int, usage *canonical.Value, upstreamMS int64, stage string) {
	c.mediaObs.errorStage = stage
	var statusPtr *int
	if finalStatus != nil {
		v := *finalStatus
		statusPtr = &v
	}
	h.recordMetric(c, key, MetricRecord{
		StatusCode: statusPtr, Usage: usage, Failed: true,
		DurationMS: upstreamMS, FirstTokenMS: upstreamMS,
	})
}

func (h *Handler) emitMediaTraceEvent(c *RequestContext, key config.KeyConfig, stage, reason, result, errStage string, upstreamStatus *int, durationMS *int64) {
	trace := activeRouteTrace(c.Request)
	if trace == nil {
		return
	}
	adapterName := mediaadapter.ProtocolChatCompletions
	downstreamPath := endpoint.APIFormat(c.Path)
	upstreamPath := c.mediaObs.upstreamPath
	proto := mediaadapter.ProtocolChatCompletions
	trace.event(routetrace.Event{
		Kind: "media", Stage: &stage, Reason: &reason, Protocol: &proto, Result: &result,
		Adapter: &adapterName, UpstreamPath: &upstreamPath, DownstreamPath: &downstreamPath,
		ErrorStage: stringPtrIfNotEmpty(errStage), Target: traceKeyTarget(trace, c, key),
		UpstreamStatus: upstreamStatus, DurationMS: durationMS,
	})
}

func stringPtrIfNotEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func (h *Handler) setMediaTraceFinal(c *RequestContext, key config.KeyConfig, upstreamStatus *int) {
	trace := activeRouteTrace(c.Request)
	if trace == nil {
		return
	}
	trace.final = &routetrace.Final{Target: traceKeyTarget(trace, c, key), UpstreamStatus: upstreamStatus}
}

// —— 视频适配与本地异步任务 ——

func (h *Handler) submitOrRunAdaptedVideo(c *RequestContext, key config.KeyConfig, eff mediaadapter.EffectiveConfig, upstreamModelID string) attempt {
	prepared, aerr := mediaadapter.PrepareVideoRequest(mediaadapter.BuildOptions{
		Ctx:           contextOf(c.Request),
		Fetcher:       h.mediaFetcher(),
		Config:        eff,
		UpstreamModel: upstreamModelID,
		BaseURL:       key.BaseURL,
		InboundPath:   c.Path,
		ContentType:   c.Request.Header.Get("Content-Type"),
		RawBody:       c.OriginalRaw,
		Payload:       c.Payload,
	})
	if aerr != nil {
		h.emitMediaTraceEvent(c, key, "media_adapter", "convert_request", "rejected", aerr.Stage, nil, nil)
		return errorAttemptResult(aerr, "")
	}

	mgr, err := h.getOrCreateMediaTasks(c.Config)
	if err != nil {
		h.logger.Error("打开本地异步视频任务存储失败", "error", err)
		ae := mediaadapter.NewError(http.StatusServiceUnavailable, "task_store_unavailable", mediaadapter.StageTask, "本地异步视频任务存储不可用")
		return errorAttemptResult(ae, "")
	}
	payloadJSON, err := json.Marshal(prepared)
	if err != nil {
		ae := mediaadapter.NewError(http.StatusInternalServerError, "task_payload_failed", mediaadapter.StageTask, "序列化视频任务参数失败")
		return errorAttemptResult(ae, "")
	}

	callerType, ownerID := callerOwnership(c)
	accessKeyID := ""
	if c.AccessKey != nil {
		accessKeyID = c.AccessKey.ID
	}
	idem := strings.TrimSpace(c.Request.Header.Get("Idempotency-Key"))

	// 视频生成使用配置的上游模型名（ChatBody 在 worker 内按实际上游模型渲染）。
	submitModel := c.RequestedModelID
	if submitModel == "" {
		submitModel = c.RequestedModelName
	}
	task, _, submitErr := mgr.Submit(mediatask.SubmitInput{
		Model:              submitModel,
		RequestedModelName: c.RequestedModelName,
		ResolvedModelID:    c.ModelID,
		RoutePath:          c.Path,
		RequestedKeyName:   key.Name, // 锁定验证过参数的那个目标槽位，执行时仍走 keypool 并发与权限检查
		Workspace:          c.Workspace,
		CallerType:         callerType,
		OwnerID:            ownerID,
		AccessKeyID:        accessKeyID,
		Seconds:            prepared.Seconds,
		Size:               prepared.Size,
		IdempotencyKey:     idem,
		PayloadJSON:        payloadJSON,
		TimeoutSeconds:     eff.TaskTimeout.Seconds(),
		ResultTTLSeconds:   eff.ResultTTL.Seconds(),
		TaskTTLSeconds:     eff.TaskTTL.Seconds(),
	})
	if submitErr != nil {
		ae := mediaadapter.AsError(submitErr)
		h.emitMediaTraceEvent(c, key, "task_queue", "submit_task", "rejected", ae.Stage, nil, nil)
		return errorAttemptResult(ae, "")
	}

	shouldWait := eff.VideoTaskMode == mediaadapter.VideoTaskSync
	if q, ok := parseBoolQuery(c.Request.URL.Query().Get("wait")); ok {
		shouldWait = q
	}
	if shouldWait {
		return h.waitForVideoTask(c, mgr, task.ID, eff.TaskTimeout)
	}
	// 异步提交不新增模型生成指标；唯一一条生成指标由后台 worker 在真正调用上游时写入。
	body := publicVideoTaskJSON(task, c.now().Unix())
	h.emitMediaTraceEvent(c, key, "task_queue", "submit_task", "completed", "", nil, nil)
	return &attemptResult{status: http.StatusOK, headers: map[string]string{}, body: body, isJSON: true}
}

func callerOwnership(c *RequestContext) (string, string) {
	if c.AccessKey != nil {
		return "access_key", c.AccessKey.ID
	}
	if c.CallerType == "workspace" {
		ws := c.Workspace
		if ws == "" {
			ws = config.DefaultWorkspace
		}
		return "workspace", ws
	}
	return "local", "local"
}

func parseBoolQuery(raw string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes":
		return true, true
	case "0", "false", "no":
		return false, true
	default:
		return false, false
	}
}

func publicVideoTaskJSON(t *mediatask.Task, nowUnix int64) []byte {
	type taskError struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	type publicTask struct {
		ID          string     `json:"id"`
		Object      string     `json:"object"`
		Model       string     `json:"model"`
		Status      string     `json:"status"`
		Progress    *int       `json:"progress,omitempty"`
		CreatedAt   int64      `json:"created_at"`
		CompletedAt int64      `json:"completed_at,omitempty"`
		Seconds     string     `json:"seconds,omitempty"`
		Size        string     `json:"size,omitempty"`
		URL         string     `json:"url,omitempty"`
		ExpiresAt   int64      `json:"expires_at"`
		Error       *taskError `json:"error,omitempty"`
	}
	model := t.RequestedModelName
	if model == "" {
		model = t.Model
	}
	out := publicTask{
		ID: t.ID, Object: "video", Model: model, Status: t.Status, Progress: t.Progress,
		CreatedAt: t.CreatedAt, CompletedAt: t.CompletedAt, Seconds: t.Seconds, Size: t.Size,
		ExpiresAt: t.ExpiresAt,
	}
	if t.Status == mediatask.StatusCompleted {
		if u := t.PublicURL(); u != "" && (t.ContentExpiresAt == 0 || nowUnix < t.ContentExpiresAt) {
			out.URL = u
			if t.ContentExpiresAt > 0 {
				out.ExpiresAt = t.ContentExpiresAt
			}
		}
	}
	if t.Status == mediatask.StatusFailed {
		code := sanitizeErrorCode(t.ErrorCode)
		msg := mediaadapter.SanitizeMessage(t.ErrorMessage)
		if msg == "" {
			msg = "视频生成失败"
		}
		out.Error = &taskError{Code: code, Message: msg}
	}
	b, _ := mediaadapter.MarshalJSON(out)
	return b
}

func sanitizeErrorCode(code string) string {
	if code == "" || len(code) > 64 {
		return "video_generation_failed"
	}
	for _, r := range code {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_' {
			return "video_generation_failed"
		}
	}
	return code
}

func taskFailureToError(t *mediatask.Task) *mediaadapter.Error {
	status := http.StatusBadGateway
	switch t.ErrorCode {
	case "task_timeout":
		status = http.StatusGatewayTimeout
	case "upstream_auth_failed":
		status = http.StatusUnauthorized
	case "upstream_rate_limited":
		status = http.StatusTooManyRequests
	case "permission_revoked":
		status = http.StatusForbidden
	case "interrupted":
		status = http.StatusServiceUnavailable
	}
	ae := mediaadapter.NewError(status, sanitizeErrorCode(t.ErrorCode), t.ErrorStage, "%s", t.ErrorMessage)
	return ae
}

func (h *Handler) waitForVideoTask(c *RequestContext, mgr *mediatask.Manager, taskID string, timeout time.Duration) attempt {
	if timeout <= 0 {
		timeout = 30 * time.Minute
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	for {
		task, err := mgr.Get(taskID)
		if err != nil {
			ae := mediaadapter.NewError(http.StatusNotFound, "video_task_not_found", mediaadapter.StageTask, "视频任务不存在")
			return errorAttemptResult(ae, "")
		}
		switch task.Status {
		case mediatask.StatusCompleted:
			return &attemptResult{status: http.StatusOK, headers: map[string]string{}, body: publicVideoTaskJSON(task, c.now().Unix()), isJSON: true}
		case mediatask.StatusFailed:
			return errorAttemptResult(taskFailureToError(task), task.ID)
		}
		select {
		case <-contextOf(c.Request).Done():
			// 调用方断开后台任务仍继续执行（避免已发出的上游生成失去归属后被重复提交）。
			// 不额外写模型指标：后台 worker 会为真实上游生成写唯一一条指标。
			return cancellationResultForPath(c.Path)
		case <-timer.C:
			ae := mediaadapter.NewError(http.StatusGatewayTimeout, "task_timeout", mediaadapter.StageTaskTimeout, "等待视频生成超时；后台任务仍可按任务 ID 查询，请勿重复提交")
			return errorAttemptResult(ae, taskID)
		case <-ticker.C:
		}
	}
}

// executeVideoMediaTask 是 mediatask.Executor：后台 worker 在独立任务上下文中执行一次视频生成。
// 复用当前运行时租约、KeyPool 选键/并发上限/冻结规则、上游客户端和 metrics 指标通道；不走 HTTP 回环。
func (h *Handler) executeVideoMediaTask(ctx context.Context, task *mediatask.Task) (*mediatask.ExecutionOutput, error) {
	lease, err := h.manager.Acquire()
	if err != nil {
		return nil, mediaadapter.NewError(http.StatusServiceUnavailable, "service_closing", mediaadapter.StageTask, "服务正在关停")
	}
	defer lease.Release()
	resources := lease.Resources
	cfg := resources.Config
	pool := keyPoolOf(resources)
	if cfg == nil || pool == nil {
		return nil, mediaadapter.NewError(http.StatusServiceUnavailable, "runtime_unavailable", mediaadapter.StageTask, "运行时未就绪")
	}

	// 执行前按当前生效配置重新校验调用方凭据是否仍存在且启用、模型权限是否仍允许。
	var accessKey *config.AccessKeyConfig
	switch task.CallerType {
	case "access_key":
		for i := range cfg.AccessKeys {
			candidate := &cfg.AccessKeys[i]
			if candidate.ID == task.AccessKeyID {
				if candidate.Enabled {
					accessKey = candidate
				}
				break
			}
		}
		if accessKey == nil || (!accessKey.AllowsModel(task.RequestedModelName) && !accessKey.AllowsModel(task.Model)) {
			return nil, mediaadapter.NewError(http.StatusForbidden, "permission_revoked", mediaadapter.StageTask, "任务所属访问密钥已被停用、删除或失去模型权限，未发起上游生成")
		}
	case "workspace":
		foundWorkspace := false
		for _, w := range cfg.Workspaces {
			if w.Name == task.Workspace && w.InferenceKey != "" {
				foundWorkspace = true
				break
			}
		}
		if !foundWorkspace {
			return nil, mediaadapter.NewError(http.StatusForbidden, "permission_revoked", mediaadapter.StageTask, "任务所属工作空间推理凭据已不存在，未发起上游生成")
		}
		if allowed, restricted := cfg.WorkspaceAllowedModels(task.Workspace); restricted && !allowed[task.RequestedModelName] && !allowed[task.ResolvedModelID] {
			return nil, mediaadapter.NewError(http.StatusForbidden, "permission_revoked", mediaadapter.StageTask, "任务模型已不在工作空间允许范围内，未发起上游生成")
		}
	}

	key, err := pool.KeyByName(task.ResolvedModelID, task.RequestedKeyName, accessKey)
	if err != nil {
		return nil, mediaadapter.NewError(http.StatusServiceUnavailable, "target_unavailable", mediaadapter.StageTask, "任务选定的上游目标在当前配置下不可用，未改道到其他供应商")
	}
	var providerMA *mediaadapter.Config
	if provider := cfg.ProviderByID(key.Provider); provider != nil {
		providerMA = provider.MediaAdapter
	}
	eff, effErr := mediaadapter.Resolve(providerMA, key.MediaAdapter)
	if effErr != nil || eff.VideoGeneration != mediaadapter.ProtocolChatCompletions {
		return nil, mediaadapter.NewError(http.StatusBadRequest, "config_changed", mediaadapter.StageConfig, "任务目标当前已不再启用 Chat 媒体转换，为避免向原生媒体接口误发 Chat 请求已中止")
	}

	// 遵守 keypool 的凭据与供应商并发上限及冻结规则：满了则等待，绝不绕过；超时取消安全退出。
	for {
		acqErr := pool.AcquireKey(task.ResolvedModelID, key.Name)
		if acqErr == nil {
			break
		}
		if errors.Is(acqErr, keypool.ErrConcurrencyLimited) {
			select {
			case <-ctx.Done():
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					return nil, mediaadapter.NewError(http.StatusGatewayTimeout, "task_timeout", mediaadapter.StageTaskTimeout, "等待供应商并发名额超时")
				}
				return nil, mediaadapter.NewError(499, "request_canceled", mediaadapter.StageCanceled, "任务已取消")
			case <-time.After(300 * time.Millisecond):
				continue
			}
		}
		return nil, mediaadapter.NewError(http.StatusServiceUnavailable, "key_unavailable", mediaadapter.StageTask, "选定上游 Key 当前不可用于生成（如额度冻结），未发起上游请求")
	}

	// 租约释放在 defer（releaseOnce）里保证恰好一次，覆盖后续发送与响应读取的所有退出分支。
	released := false
	defer func() {
		if !released {
			pool.ReleaseKey(task.ResolvedModelID, key.Name)
		}
	}()

	var prepared mediaadapter.PreparedMediaRequest
	if err := json.Unmarshal(task.PayloadJSON, &prepared); err != nil {
		pool.ReleaseKey(task.ResolvedModelID, key.Name)
		released = true
		return nil, mediaadapter.NewError(http.StatusInternalServerError, "task_payload_corrupt", mediaadapter.StageTask, "视频任务载荷损坏")
	}
	upstreamModel := upstreamModelOr(task.ResolvedModelID, key.UpstreamModel)
	chatBody, bodyErr := prepared.ChatBody(upstreamModel)
	if bodyErr != nil {
		pool.ReleaseKey(task.ResolvedModelID, key.Name)
		released = true
		return nil, mediaadapter.NewError(http.StatusInternalServerError, "chat_build_failed", mediaadapter.StageConfig, "构造上游视频 Chat 请求失败")
	}

	routes := cfg.UpstreamRoutesForBaseURL(key.BaseURL)
	chatPath := upstreamPathFor("chat/completions", nil, true, routes)
	chatURL := proxysupport.JoinURL(key.BaseURL, chatPath)
	chatPathOnly := "/" + strings.TrimLeft(chatPath, "/")
	if u, perr := url.Parse(chatURL); perr == nil && u.Path != "" {
		chatPathOnly = u.Path
	}

	syntheticReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, "/v1/"+task.RoutePath, bytes.NewReader(task.PayloadJSON))
	nowFn := h.now
	if nowFn == nil {
		nowFn = time.Now
	}
	mc := &RequestContext{
		Path: task.RoutePath, Request: syntheticReq, Runtime: resources,
		AccessKey: accessKey, CallerType: task.CallerType,
		Payload:          canonical.NewObjectOf(canonical.ObjectPair{Key: "model", Value: canonical.NewString(upstreamModel)}),
		OriginalRaw:      task.PayloadJSON,
		RequestedModelID: task.Model, ModelID: task.ResolvedModelID,
		Config: cfg, Workspace: task.Workspace, now: nowFn,
		upstreamCalls:   &upstreamCallCounter{max: 1},
		mediaNoFallback: true,
		mediaObs: mediaObsFields{
			adapted: true, adapter: mediaadapter.ProtocolChatCompletions, profile: eff.Profile,
			upstreamPath: chatPathOnly, taskID: task.ID,
		},
	}
	timeout := time.Duration(task.TimeoutSeconds * float64(time.Second))
	client := h.longUpstreamClient(resources, timeout)
	call := h.performAdaptedChatCall(mc, client, key, chatURL, chatBody)
	// 生成响应已读完即释放生成并发名额（后续本地下载成品不再占用生成槽位）。
	pool.ReleaseKey(task.ResolvedModelID, key.Name)
	released = true

	if call.Response != nil {
		upStatus := call.Response.StatusCode
		mc.mediaObs.upstreamStatus = &upStatus
	}

	if call.Err != nil {
		if ctx.Err() != nil || errors.Is(contextOf(mc.Request).Err(), context.Canceled) {
			stage := mediaadapter.StageCanceled
			code := "request_canceled"
			status := http.StatusRequestTimeout
			msg := "后台视频任务已取消"
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				stage = mediaadapter.StageTaskTimeout
				code = "task_timeout"
				status = http.StatusGatewayTimeout
				msg = "视频生成超过任务超时时间"
			}
			mc.mediaObs.errorStage = stage
			h.recordAdaptedMetric(mc, key, nil, nil, call.UpstreamMS, stage)
			// 超时/中断结果不确定，保持 key 健康中性，绝不重发上游生成。
			return nil, &mediaadapter.Error{Status: status, Code: code, Stage: stage, Message: msg, SentUpstream: !call.NotSent}
		}
		mc.mediaObs.errorStage = mediaadapter.StageUpstream
		h.recordAdaptedMetric(mc, key, nil, nil, call.UpstreamMS, mediaadapter.StageUpstream)
		pool.MarkFailure(task.ResolvedModelID, key.Name, nil, nil)
		return nil, mediaadapter.NewError(http.StatusBadGateway, "upstream_transport_error", mediaadapter.StageUpstream, "上游视频生成连接失败或超时；结果状态不确定，已停止且不会自动重试")
	}

	resp := call.Response
	statusCode := resp.StatusCode
	if statusCode < 200 || statusCode >= 300 {
		ae := mediaadapter.UpstreamHTTPError(statusCode, call.Body)
		mc.mediaObs.errorStage = ae.Stage
		h.recordAdaptedMetric(mc, key, &ae.Status, h.extractUsage(call.Body), call.UpstreamMS, ae.Stage)
		h.recordKeyHealthFromResponse(mc, key, statusCode, resp.Header, call.Body)
		return nil, ae
	}

	items, perr := mediaadapter.ParseVideoResponse(call.Body, eff.ResponseParser, key.BaseURL)
	if perr != nil {
		mc.mediaObs.errorStage = perr.Stage
		h.recordAdaptedMetric(mc, key, &perr.Status, h.extractUsage(call.Body), call.UpstreamMS, perr.Stage)
		return nil, perr
	}

	item := items[0]
	if item.Base64 != "" {
		raw, derr := base64.StdEncoding.DecodeString(item.Base64)
		if derr != nil || mediaadapter.SniffVideoMIME(raw) == "" {
			mc.mediaObs.errorStage = mediaadapter.StageMediaParse
			h.recordAdaptedMetric(mc, key, ptrInt(http.StatusBadGateway), h.extractUsage(call.Body), call.UpstreamMS, mediaadapter.StageMediaParse)
			return nil, mediaadapter.NewError(http.StatusBadGateway, "media_parse_failed", mediaadapter.StageMediaParse, "视频 Base64 成品校验失败")
		}
		mc.mediaObs.errorStage = ""
		okStatus := http.StatusOK
		h.recordMetric(mc, key, MetricRecord{StatusCode: &okStatus, Usage: h.extractUsage(call.Body), DurationMS: call.UpstreamMS, FirstTokenMS: call.UpstreamMS})
		h.recordKeyHealthFromResponse(mc, key, statusCode, resp.Header, call.Body)
		return &mediatask.ExecutionOutput{Data: raw, MIME: mediaadapter.SniffVideoMIME(raw)}, nil
	}

	fetchPolicy := mediaadapter.OutputFetchPolicyFor(eff, key.BaseURL, mediaadapter.FetchVideo)
	dlStart := nowFn()
	media, ferr := h.mediaFetcher().Fetch(ctx, item.URL, fetchPolicy, mediaadapter.FetchVideo)
	downloadMS := elapsedMS(dlStart, nowFn())
	mc.mediaObs.downloadMS = downloadMS
	if ferr != nil {
		mc.mediaObs.errorStage = mediaadapter.StageMediaDownload
		h.recordAdaptedMetric(mc, key, ptrInt(http.StatusBadGateway), h.extractUsage(call.Body), call.UpstreamMS, mediaadapter.StageMediaDownload)
		return nil, &mediaadapter.Error{
			Status: http.StatusBadGateway, Code: "media_download_failed", Stage: mediaadapter.StageMediaDownload,
			Message: mediaadapter.SanitizeMessage("视频已生成，但受控下载成品失败：" + ferr.Message), UpstreamStatus: statusCode, SentUpstream: true,
		}
	}
	if mediaadapter.SniffVideoMIME(media.Bytes) == "" {
		mc.mediaObs.errorStage = mediaadapter.StageMediaDownload
		h.recordAdaptedMetric(mc, key, ptrInt(http.StatusBadGateway), h.extractUsage(call.Body), call.UpstreamMS, mediaadapter.StageMediaDownload)
		return nil, mediaadapter.NewError(http.StatusBadGateway, "unsupported_media_type", mediaadapter.StageMediaDownload, "下载的视频成品不是有效视频容器")
	}

	mc.mediaObs.errorStage = ""
	okStatus := http.StatusOK
	h.recordMetric(mc, key, MetricRecord{StatusCode: &okStatus, Usage: h.extractUsage(call.Body), DurationMS: call.UpstreamMS, FirstTokenMS: call.UpstreamMS})
	h.recordKeyHealthFromResponse(mc, key, statusCode, resp.Header, call.Body)
	return &mediatask.ExecutionOutput{Data: media.Bytes, MIME: media.MIME}, nil
}

// handleLocalVideoTask 处理本地异步视频任务的查询与内容下载。
// 每次请求都重新按当前运行时配置鉴权与校验权限；从不写入模型生成指标、从不重发上游生成。
func (h *Handler) handleLocalVideoTask(w http.ResponseWriter, request *http.Request, path string, resources *runtime.RuntimeResources) {
	writeMediaError := func(ae *mediaadapter.Error) {
		res := errorAttemptResult(ae, "")
		res.writeTo(w)
	}
	cfg := resources.Config
	authz := h.authorize(request, cfg)
	if authz == nil {
		writeMediaError(mediaadapter.NewError(http.StatusUnauthorized, "invalid_api_key", mediaadapter.StageClientValidation, "本地 API key 验证失败"))
		return
	}
	if authz.Denied != "" {
		writeMediaError(mediaadapter.NewError(http.StatusForbidden, "access_key_disabled", mediaadapter.StageClientValidation, "%s", authz.Denied))
		return
	}

	trace := h.beginRouteTrace(request, request.Header, cfg, authz, endpoint.APIFormat(path))
	if trace != nil {
		trace.setStream(false)
		trace.preflight("direct")
	}

	rest := strings.TrimPrefix(path, "videos/")
	isContent := false
	id := rest
	if strings.HasSuffix(rest, "/content") {
		id = strings.TrimSuffix(rest, "/content")
		isContent = true
	}
	if !strings.HasPrefix(id, mediatask.IDPrefix) || strings.Contains(id, "/") || len(id) <= len(mediatask.IDPrefix) {
		writeMediaError(mediaadapter.NewError(http.StatusNotFound, "video_task_not_found", mediaadapter.StageTask, "视频任务不存在"))
		return
	}
	if request.Method != http.MethodGet {
		res := errorAttemptResult(mediaadapter.NewError(http.StatusMethodNotAllowed, "method_not_allowed", mediaadapter.StageClientValidation, "视频任务查询与内容下载仅支持 GET"), "")
		res.headers["Allow"] = http.MethodGet
		res.writeTo(w)
		return
	}

	callerType := "local"
	ownerID := "local"
	fullLocal := false
	var accessKey *config.AccessKeyConfig
	switch {
	case authz.AccessKey != nil:
		callerType, ownerID, accessKey = "access_key", authz.AccessKey.ID, authz.AccessKey
	case authz.Workspace != "":
		callerType, ownerID = "workspace", authz.Workspace
	default:
		if (h.authorizer == nil && cfg.LocalAPIKey != "") || authz.TraceFull {
			fullLocal = true
		}
	}

	// 惰性打开持久化任务库：进程重启后即使尚未提交新任务，首次查询/下载也会加载历史任务并执行启动恢复。
	mgr, mgrErr := h.getOrCreateMediaTasks(cfg)
	if mgrErr != nil {
		h.logger.Error("打开本地视频任务库失败", "error", mgrErr)
		writeMediaError(mediaadapter.NewError(http.StatusServiceUnavailable, "task_store_unavailable", mediaadapter.StageTask, "视频任务存储暂不可用"))
		return
	}
	task, err := mgr.Get(id)
	if errors.Is(err, mediatask.ErrNotFound) || task == nil {
		writeMediaError(mediaadapter.NewError(http.StatusNotFound, "video_task_not_found", mediaadapter.StageTask, "视频任务不存在"))
		return
	}
	if !mgr.CanAccess(task, callerType, ownerID, fullLocal) {
		// 跨 Access Key / Workspace 越权查询一律 404，不泄露任务是否存在。
		writeMediaError(mediaadapter.NewError(http.StatusNotFound, "video_task_not_found", mediaadapter.StageTask, "视频任务不存在"))
		return
	}

	// 查询与下载时重新校验当前模型/供应商授权是否仍有效。
	if accessKey != nil {
		if !accessKey.AllowsModel(task.RequestedModelName) && !accessKey.AllowsModel(task.Model) {
			writeMediaError(mediaadapter.NewError(http.StatusForbidden, "model_not_allowed", mediaadapter.StageClientValidation, "当前访问密钥已无权访问该任务的模型"))
			return
		}
	}
	if callerType == "workspace" {
		if allowed, restricted := cfg.WorkspaceAllowedModels(ownerID); restricted && !allowed[task.RequestedModelName] && !allowed[task.ResolvedModelID] {
			writeMediaError(mediaadapter.NewError(http.StatusForbidden, "workspace_model_not_allowed", mediaadapter.StageClientValidation, "当前工作空间已无权访问该任务的模型"))
			return
		}
	}

	if !isContent {
		body := publicVideoTaskJSON(task, time.Now().Unix())
		res := &attemptResult{status: http.StatusOK, headers: map[string]string{"Cache-Control": "no-store"}, body: body, isJSON: true}
		res.writeTo(w)
		return
	}

	if task.Status != mediatask.StatusCompleted {
		ae := mediaadapter.NewError(http.StatusConflict, "task_not_completed", mediaadapter.StageTask, "视频任务尚未完成（当前状态：%s）", task.Status)
		writeMediaError(ae)
		return
	}
	f, size, mimeType, err := mgr.OpenContent(id)
	if err != nil {
		switch {
		case errors.Is(err, mediatask.ErrResultExpired):
			writeMediaError(mediaadapter.NewError(http.StatusGone, "result_expired", mediaadapter.StageTask, "视频成品已超过保存期限或已被容量清理"))
		case errors.Is(err, mediatask.ErrResultUnavailable):
			writeMediaError(mediaadapter.NewError(http.StatusConflict, "result_unavailable", mediaadapter.StageTask, "视频成品当前不可用"))
		default:
			writeMediaError(mediaadapter.NewError(http.StatusNotFound, "video_task_not_found", mediaadapter.StageTask, "视频任务不存在"))
		}
		return
	}
	defer f.Close()

	if mimeType == "" {
		mimeType = "video/mp4"
	}
	w.Header().Set("Content-Type", mimeType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`inline; filename="%s%s"`, task.ID, mediaadapter.ExtensionForMIME(mimeType)))
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	http.ServeContent(w, request, "video"+mediaadapter.ExtensionForMIME(mimeType), time.Unix(task.UpdatedAt, 0), f)
}

func ptrInt(v int) *int { return &v }
