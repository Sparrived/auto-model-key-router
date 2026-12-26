package proxy

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Sparrived/auto-model-key-router/internal/canonical"
	"github.com/Sparrived/auto-model-key-router/internal/config"
	"github.com/Sparrived/auto-model-key-router/internal/endpoint"
	"github.com/Sparrived/auto-model-key-router/internal/formatting"
	"github.com/Sparrived/auto-model-key-router/internal/keypool"
	"github.com/Sparrived/auto-model-key-router/internal/proxysupport"
	"github.com/Sparrived/auto-model-key-router/internal/quota"
	"github.com/Sparrived/auto-model-key-router/internal/routetrace"
	"github.com/Sparrived/auto-model-key-router/internal/runtime"
)

// Tavily 用 432 表示额度耗尽；仅搜索请求把这类响应作为换 Key 信号。
func tavilyQuotaExceeded(path string, status int) bool {
	return (status == 432 || status == http.StatusPaymentRequired) && endpoint.FamilyOf(path) == endpoint.FamilyTavily
}

func retryableForPath(path string, status int) bool {
	return IsRetryableStatus(status) || tavilyQuotaExceeded(path, status)
}

// attempt 是一次尝试的结果：要么是一个已经就绪的非流式响应，要么是一段待执行的
// 流式响应。
//
// 之所以要接口而不是结构体：流式响应的状态码与响应头**必须在开始写之前**确定
// （决定是否走备选模型），而写完之后的字节不再属于任何「响应对象」。用两种具体
// 类型承载两种生命周期的结果，接口只暴露「状态码 + 写 + 标记备选」三件事。
type attempt interface {
	// statusCode 返回将写给下游（或已写）的状态码。
	statusCode() int
	// writeTo 把结果写到下游。
	writeTo(w http.ResponseWriter)
	// markFallback 标记该结果来自备选模型（必须在 writeTo 之前调用）。
	markFallback()
}

// handleSingleTarget 在同一个目标模型上循环尝试，直到成功或预算耗尽。
//
// 移植 proxy_handler.py:166。循环体的三个不变量：
//   - **排除集只在会换 Key 时增长**（rotatesKeys）；否则重试用的是同一个 Key，
//     排除它会让 next_key 直接失败；
//   - **首字节超时且不会换 Key 时立刻返回**：再等一轮只是把同一个慢上游的等待
//     时间乘以重试次数，对调用方没有任何新信息（proxy_handler.py:183）；
//   - **key 的释放恰好一次**：普通路径由 runAttempt 的 defer 负责，流式路径交给
//     streamLifecycle.Finish（proxy_handler.py:192、1148）。这一条是全项目最容易
//     泄漏在途计数/租约的地方。
func (h *Handler) handleSingleTarget(context *RequestContext) attempt {
	excluded := map[string]bool{}
	var lastError attempt

	for attemptIndex := 0; attemptIndex < context.Attempts; attemptIndex++ {
		if downstreamCanceled(context) {
			if lastError != nil {
				return lastError
			}
			return cancellationResultForPath(context.Path)
		}
		selected, selectionError := h.selectKey(context, excluded)
		if selectionError != nil {
			// 候选全被「余额不足」限流，而这次请求**已经拿到过上游的真实响应**
			// （429/403 这类可重试状态码 + 欠费文案）：如实把它交给调用方。
			//
			// 否则会出这样一条链：单 key 部署 + OpenAI 的 429 insufficient_quota →
			// 第 0 轮记下限流并返回可重试错误 → 第 1 轮候选集合为空 → 503「模型 X 没有
			// 可用 key」。调用方与按状态码告警的监控同时失去上游原文与重试语义，而这
			// 恰恰是我们自己造成的、并非上游的事实。
			//
			// 只在「候选全是欠费限流」时走这条路：候选因 excluded/冷却而空是既有语义
			// （重试预算用完时回 503），不在本次改动范围内。
			if lastError != nil && (endpoint.IsGemini(context.Path) || h.allCandidatesBalanceLimited(context)) {
				return lastError
			}
			return selectionError
		}
		key := *selected // 每轮独立副本，避免闭包捕获到下一轮的值
		if context.trustedOnly && !context.trusts(key) {
			context.pool().ReleaseKey(context.ModelID, key.Name)
			if endpoint.IsGemini(context.Path) {
				return geminiResult(http.StatusServiceUnavailable)
			}
			return jsonResult(http.StatusServiceUnavailable, jsonErrorResponse("所选供应商不受信任，请求未发送"))
		}
		result, retryError := h.runAttempt(context, key, attemptIndex, excluded)
		if retryError != nil {
			if !context.upstreamCalls.hasRemaining() && attemptIndex+1 < context.Attempts {
				context.upstreamCalls.take()
				return retryError
			}
			lastError = retryError
			continue
		}
		return result
	}
	if lastError != nil {
		return lastError
	}
	if endpoint.IsGemini(context.Path) {
		return geminiResult(http.StatusServiceUnavailable)
	}
	return jsonResult(http.StatusServiceUnavailable, jsonErrorResponse("没有可用 key"))
}

// runAttempt 执行一轮尝试并**恰好一次**释放 key（流式除外）。
//
// 返回值二选一非 nil：result 是要写回下游的响应，retryError 表示这一轮失败但
// 预算没用完、应当继续下一轮。
func (h *Handler) runAttempt(
	context *RequestContext,
	key config.KeyConfig,
	attemptIndex int,
	excluded map[string]bool,
) (attempt, attempt) {
	if rotatesKeys(context) {
		excluded[key.Name] = true
	}
	trace := activeRouteTrace(context.Request)
	if trace != nil {
		trace.lastSend = nil
	}
	outcome := h.executeAttempt(context, key, attemptIndex)
	outcome.restoreText(context.restoreValues)
	if trace != nil {
		outcome.response = trace.bind(outcome.response)
		outcome.retryErr = trace.bind(outcome.retryErr)
	}

	// 流式响应在写完后由 streamLifecycle.Finish 释放 key；其余路径在这里释放。
	// 判定必须用 outcome.stream，而不是 outcome.response——流式尝试的 response
	// 字段恒为 nil。
	if outcome.stream == nil {
		defer context.pool().ReleaseKey(context.ModelID, key.Name)
	}
	if outcome.retryErr != nil {
		if downstreamCanceled(context) || (context.upstreamCalls != nil && context.upstreamCalls.blocked) ||
			(!outcome.retrySameKey && !rotatesKeys(context)) {
			// 调用预算耗尽或下游已结束时不能继续；首字节超时且不会换 Key 也一样。
			return outcome.retryErr, nil
		}
		return nil, outcome.retryErr
	}
	if outcome.stream != nil {
		// 流式响应：key 由 streamLifecycle.Finish 释放（**唯一**释放路径）。
		if trace != nil {
			return trace.bind(outcome.stream), nil
		}
		return outcome.stream, nil
	}
	if outcome.response == nil {
		// 参照实现在这里抛 RuntimeError；对下游而言等价于 502。
		return internalErrorResult("proxy attempt completed without a response"), nil
	}
	return outcome.response, nil
}

// attemptResult 是一次尝试后可直接写回下游的**非流式**结果。
type attemptResult struct {
	status  int
	headers map[string]string
	body    []byte
	isJSON  bool
	// fallback 为 true 时补 X-AMKR-Fallback: true（仅备选模型成功时）。
	fallback bool
}

// statusCode 返回状态码。
func (r *attemptResult) statusCode() int {
	if r == nil {
		return http.StatusBadGateway
	}
	return r.status
}

// markFallback 标记来自备选模型。
func (r *attemptResult) markFallback() { r.fallback = true }

// writeTo 把结果写到下游。
//
// 头部按 proxysupport.ResponseHeaders 的规则设置（剔除逐跳头、重复头按序拼接）；
// isJSON 时把 content-type 固定为 application/json，与 Starlette 的 JSONResponse
// 一致（它会**覆盖**上游给的 content-type）。
func (r *attemptResult) writeTo(w http.ResponseWriter) {
	if r == nil {
		writeJSON(w, http.StatusBadGateway, jsonErrorResponse("上游请求失败"))
		return
	}
	headers := w.Header()
	for key, value := range r.headers {
		headers.Set(key, value)
	}
	if r.fallback {
		headers.Set("X-AMKR-Fallback", "true")
	}
	if r.isJSON {
		headers.Set("content-type", "application/json")
	}
	headers.Set("content-length", strconv.Itoa(len(r.body)))
	w.WriteHeader(r.status)
	_, _ = w.Write(r.body)
}

// jsonResult 构造一个 JSON 结果。
func jsonResult(status int, payload *canonical.Value) *attemptResult {
	return &attemptResult{
		status:  status,
		headers: map[string]string{},
		body:    []byte(canonical.DumpsOrdered(payload)),
		isJSON:  true,
	}
}

// rawResult 构造一个字节级透传结果。
func rawResult(status int, headers map[string]string, body []byte) *attemptResult {
	if headers == nil {
		headers = map[string]string{}
	}
	return &attemptResult{status: status, headers: headers, body: body}
}

// internalErrorResult 表示编排器自身的不变量被破坏（不可能状态）。
func internalErrorResult(message string) *attemptResult {
	return jsonResult(http.StatusBadGateway, jsonErrorResponse(message))
}

// 选定上游后才能确定 max_completion_tokens 是否是任务上限的别名。
// 与 prepare 一样，冲突时明确拒绝，不让客户端通过新字段覆盖任务预算。
func openAITaskConflict(c *RequestContext, api proxysupport.OpenAIEndpoint) attempt {
	if api == "" || c.TaskParams.Lookup("max_tokens") == nil || c.Payload.Lookup("max_completion_tokens") == nil {
		return nil
	}
	return jsonResult(http.StatusBadRequest, jsonErrorResponse(
		"任务 "+c.RequestedModelName+" 已固定参数 max_completion_tokens，调用方不能再传这些参数"))
}

// executeAttempt 执行一次尝试：选路径、探能力、发请求、按分支处理响应。
//
// 移植 proxy_handler.py:439。这是全链路最长的一段，分支顺序不可交换。
func (h *Handler) executeAttempt(context *RequestContext, key config.KeyConfig, attemptIndex int) attemptOutcome {
	if downstreamCanceled(context) {
		h.logger.Debug("请求取消，上游调用未发起", "model_id", context.ModelID,
			"key_name", key.Name, "provider", key.Provider, "path", "/v1/"+context.Path)
		return attemptOutcome{response: cancellationResultForPath(context.Path)}
	}
	upstreamRoutes := context.Config.UpstreamRoutesForBaseURL(key.BaseURL)
	upstreamModelID := upstreamModelOr(context.ModelID, key.UpstreamModel)
	if outcome, handled := h.mediaAdapterAttemptIfEnabled(context, key, upstreamModelID); handled {
		return outcome
	}

	// 自定义路由里显式配置了对应方言时，即使模型没开 native_first 也走原生
	// （proxy_handler.py:446）。
	customNativeRoute := (context.Path == "messages" && hasRoute(upstreamRoutes, "anthropic")) ||
		(context.Path == "responses" && hasRoute(upstreamRoutes, "responses"))
	useNative := context.UseNative || customNativeRoute
	nativeRoutePath := upstreamPathFor(context.Path, context.Payload, true, upstreamRoutes)

	if context.Path == "messages" && useNative {
		nativeSupport := context.pool().SupportsNativeEndpoint(key.BaseURL, nativeRoutePath)
		if nativeSupport == nil {
			// 能力探测在**请求路径上惰性执行**：这是新 base_url 的首次请求额外付出的
			// 1~2 次（计费的）上游调用。正结果永久缓存，负结果 600s/60s 过期。
			supported, reason := h.probeNativeMessages(context, key, upstreamModelID, nativeRoutePath)
			if downstreamCanceled(context) {
				return attemptOutcome{response: cancellationResultForPath(context.Path)}
			}
			if reason != "not_sent" {
				_ = context.pool().UpdateNativeEndpoint(key.BaseURL, supported, nativeRoutePath, reason)
			}
			nativeSupport = &supported
		}
		useNative = *nativeSupport
	} else if context.Path == "responses" {
		nativeSupport := context.pool().SupportsNativeEndpoint(key.BaseURL, nativeRoutePath)
		if nativeSupport == nil {
			// 冷缓存时探测本身也是一次上游调用。已能确定的参数冲突应在探测前拒绝。
			target := proxysupport.JoinURL(key.BaseURL, nativeRoutePath)
			if conflict := openAITaskConflict(context, proxysupport.OfficialOpenAIEndpoint(target)); conflict != nil {
				return attemptOutcome{response: conflict}
			}
			supported, reason := h.probeNativeResponses(context, key, upstreamModelID, nativeRoutePath)
			if downstreamCanceled(context) {
				return attemptOutcome{response: cancellationResultForPath(context.Path)}
			}
			if reason != "not_sent" {
				_ = context.pool().UpdateNativeEndpoint(key.BaseURL, supported, nativeRoutePath, reason)
			}
			nativeSupport = &supported
		}
		useNative = *nativeSupport
	}

	upstreamPath := upstreamPathFor(context.Path, context.Payload, useNative, upstreamRoutes)
	upstreamURL := proxysupport.JoinURL(key.BaseURL, upstreamPath)
	api := proxysupport.OfficialOpenAIEndpoint(upstreamURL)
	if conflict := openAITaskConflict(context, api); conflict != nil {
		return attemptOutcome{response: conflict}
	}

	// native=true 时上游体基本原样转发，且**不注入** stream_options（那是 OpenAI
	// 方言专有的补丁，见 proxy_support.py:84）。
	//
	// FlatPayload（multipart 表单）走**字节透传**：AMKR 只从表单里取了 model 用于
	// 路由，其余字段对它不透明，任何「重写成 JSON」的动作都会破坏请求。唯一必须改的
	// 是 model 本身——它要和 JSON 路径一样换成上游模型名，否则任务名/别名会被原样
	// 发给上游（见 flatUpstreamBody）。参照实现在这一档上不可比——它把 multipart 当
	// JSON，payload 恒为 `{}`，因此永远到不了这里（那条路径在模型校验阶段就 400 了）。
	var upstreamBody []byte
	var bodyErr error
	if context.FlatPayload {
		upstreamBody, bodyErr = flatUpstreamBody(context, upstreamModelID)
	} else {
		upstreamBody, bodyErr = proxysupport.UpstreamBody(
			context.OriginalRaw, context.Payload, upstreamModelID, context.Config,
			context.IsStream, useNative, context.ModelID, context.TaskParams, context.Path, api)
	}
	if bodyErr != nil {
		if endpoint.IsGemini(context.Path) {
			return attemptOutcome{response: geminiResult(http.StatusInternalServerError)}
		}
		h.logUpstreamNotSent(context, key, "构造上游请求体失败: "+bodyErr.Error())
		return attemptOutcome{
			retryErr:     internalErrorResult("构造上游请求体失败: " + bodyErr.Error()),
			retrySameKey: false,
		}
	}

	headers := upstreamHeaders(context, key.APIKey)
	if useNative && context.Path == "messages" {
		// 原生 Anthropic 端点必须要 anthropic-version；调用方没给时用参照实现的
		// 默认值 2023-06-01，anthropic-beta 则只在调用方给了才转发
		// （proxy_handler.py:522）。
		anthropicVersion := context.Request.Header.Get("anthropic-version")
		if anthropicVersion == "" {
			anthropicVersion = "2023-06-01"
		}
		headers["anthropic-version"] = anthropicVersion
		if anthropicBeta := context.Request.Header.Get("anthropic-beta"); anthropicBeta != "" {
			headers["anthropic-beta"] = anthropicBeta
		}
	}

	started := context.now()
	response, sendErr := h.sendUpstream(context, key, useNative, upstreamURL, headers, upstreamBody)
	finished := context.now()
	if sendErr != nil {
		durationMS := elapsedMS(started, finished)
		name, retrySameKey := classifyOutcome(sendErr)
		wantRetry := attemptIndex+1 < context.Attempts && (retrySameKey || rotatesKeys(context))
		retried := context.upstreamCalls.hasRemaining() && wantRetry
		if wantRetry && !retried && !downstreamCanceled(context) {
			context.upstreamCalls.take()
		}
		// 先区分本地拒绝，才能避免取消竞态产生虚假的上游指标。
		h.recordUpstreamFailure(context, key, sendErr, durationMS, retried)
		if downstreamCanceled(context) {
			return attemptOutcome{response: cancellationResultForPath(context.Path)}
		}
		if endpoint.IsGemini(context.Path) {
			status := http.StatusBadGateway
			if name == "ReadTimeout" {
				status = http.StatusGatewayTimeout
			}
			var notSent *upstreamNotSentError
			var capped *upstreamCapError
			if errors.As(sendErr, &notSent) && !errors.As(sendErr, &capped) {
				return attemptOutcome{response: geminiResult(http.StatusInternalServerError)}
			}
			return attemptOutcome{retryErr: geminiResult(status), retrySameKey: retrySameKey}
		}
		return attemptOutcome{
			retryErr:     jsonResult(http.StatusBadGateway, jsonErrorResponse("上游请求失败: "+name)),
			retrySameKey: retrySameKey,
		}
	}
	// 额度信号：非流式 buffered、流式响应头、>=400 与可重试分支都从这里之后分流，
	// 因此在这一处投递即可覆盖本轮的全部下游分支。
	h.observeUpstreamQuota(key, response, started)
	if endpoint.IsGemini(context.Path) {
		return h.geminiAttempt(context, key, response, started, attemptIndex)
	}
	durationMS := elapsedMS(started, finished)

	if useNative && isUnsupportedEndpointStatus(response.StatusCode) {
		content, _ := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if downstreamCanceled(context) {
			h.recordDownstreamCancellation(context, key, &response.StatusCode, content, durationMS)
			return attemptOutcome{response: errorResponseFromContent(
				response.StatusCode, content, context.Path == "messages")}
		}
		canFallback := context.upstreamCalls.hasRemaining()
		h.recordUpstreamResponse(context, key, response.StatusCode, response.Header,
			content, durationMS, canFallback, false)
		if context.Path == "messages" || context.Path == "responses" {
			_ = context.pool().UpdateNativeEndpoint(key.BaseURL, false, nativeRoutePath, "unsupported")
		}
		if !canFallback {
			context.upstreamCalls.take()
			return attemptOutcome{response: errorResponseFromContent(
				response.StatusCode, content, context.Path == "messages")}
		}
		if tr := activeRouteTrace(context.Request); tr != nil {
			target := traceKeyTarget(tr, context, key)
			tr.event(routetrace.Event{Kind: "fallback", Stage: tracePtr(traceStage(context)), Reason: tracePtr("native_to_compatible"), FromTarget: target, ToTarget: target, UpstreamStatus: tracePtr(response.StatusCode)})
		}
		h.logNativeFallback(key, response.StatusCode, upstreamURL, upstreamPath)
		fallbackPath := upstreamPathFor(context.Path, context.Payload, false, upstreamRoutes)
		fallbackURL := proxysupport.JoinURL(key.BaseURL, fallbackPath)
		api = proxysupport.OfficialOpenAIEndpoint(fallbackURL)
		if conflict := openAITaskConflict(context, api); conflict != nil {
			return attemptOutcome{response: conflict}
		}
		var fallbackBody []byte
		var fallbackBodyErr error
		if context.FlatPayload {
			fallbackBody, fallbackBodyErr = flatUpstreamBody(context, upstreamModelID)
		} else {
			fallbackBody, fallbackBodyErr = proxysupport.UpstreamBody(
				context.OriginalRaw, context.Payload, upstreamModelID, context.Config,
				context.IsStream, false, context.ModelID, context.TaskParams, context.Path, api)
		}
		if fallbackBodyErr != nil {
			h.logUpstreamNotSent(context, key, "构造上游请求体失败: "+fallbackBodyErr.Error())
			return attemptOutcome{
				retryErr:     internalErrorResult("构造上游请求体失败: " + fallbackBodyErr.Error()),
				retrySameKey: false,
			}
		}
		fallbackStarted := context.now()
		fallbackResponse, fallbackErr := h.sendUpstream(
			context, key, false, fallbackURL, upstreamHeaders(context, key.APIKey), fallbackBody)
		fallbackFinished := context.now()
		if fallbackErr != nil {
			fallbackDuration := elapsedMS(fallbackStarted, fallbackFinished)
			name, retrySameKey := classifyOutcome(fallbackErr)
			wantRetry := attemptIndex+1 < context.Attempts && (retrySameKey || rotatesKeys(context))
			retried := context.upstreamCalls.hasRemaining() && wantRetry
			if wantRetry && !retried && !downstreamCanceled(context) {
				context.upstreamCalls.take()
			}
			h.recordUpstreamFailure(context, key, fallbackErr, fallbackDuration, retried)
			if downstreamCanceled(context) {
				return attemptOutcome{response: cancellationResultForPath(context.Path)}
			}
			return attemptOutcome{
				retryErr:     jsonResult(http.StatusBadGateway, jsonErrorResponse("上游请求失败: "+name)),
				retrySameKey: retrySameKey,
			}
		}
		// 原生端点回退请求也是一次真实的上游调用：它的响应头同样可能带额度信号。
		h.observeUpstreamQuota(key, fallbackResponse, fallbackStarted)
		response = fallbackResponse
		durationMS = elapsedMS(fallbackStarted, fallbackFinished)
		started = fallbackStarted
		upstreamURL = fallbackURL
		useNative = false
	}

	retry := retryableForPath(context.Path, response.StatusCode) && attemptIndex+1 < context.Attempts
	if retry && !context.upstreamCalls.hasRemaining() {
		context.upstreamCalls.take()
	}
	if retry && context.upstreamCalls.hasRemaining() {
		content, _ := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if downstreamCanceled(context) {
			h.recordDownstreamCancellation(context, key, &response.StatusCode, content, durationMS)
			return attemptOutcome{response: errorResponseFromContent(
				response.StatusCode, content, context.Path == "messages")}
		}
		h.recordUpstreamResponse(context, key, response.StatusCode, response.Header,
			content, durationMS, true, false)
		return attemptOutcome{
			retryErr: errorResponseFromContent(response.StatusCode, content,
				context.Path == "messages"),
			retrySameKey: true,
		}
	}

	if context.IsStream && response.StatusCode >= 400 {
		content, _ := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if downstreamCanceled(context) {
			h.recordDownstreamCancellation(context, key, &response.StatusCode, content, durationMS)
			return attemptOutcome{response: errorResponseFromContent(
				response.StatusCode, content, context.Path == "messages")}
		}
		h.recordUpstreamResponse(context, key, response.StatusCode, response.Header,
			content, durationMS, false, false)
		return attemptOutcome{response: errorResponseFromContent(
			response.StatusCode, content, context.Path == "messages")}
	}

	// 400 错误且与工具有关时，尝试过滤非 function 工具重试一次。
	//
	// 只对 default 路由（对话三方言与未登记路径）生效：透传端点族（embeddings、图像、
	// 语音、视频、重排）的请求体里根本没有 tools，而它们的 input/prompt 也不该被
	// "过滤工具"这条路重写一遍（proxy_handler.py:714 只写了 embeddings，这里推广到
	// 全部透传族——判据是「这条路径的请求体会被方言改写吗」，而它正是 route kind）。
	if response.StatusCode == 400 && proxysupport.RequestRouteKind(context.Path) == "default" {
		content, _ := io.ReadAll(response.Body)
		if downstreamCanceled(context) {
			_ = response.Body.Close()
			h.recordDownstreamCancellation(context, key, &response.StatusCode, content, durationMS)
			return attemptOutcome{response: errorResponseFromContent(
				response.StatusCode, content, context.Path == "messages")}
		}
		// 官方 Responses 的工具不是 Chat 结构，不能过滤后用 Chat 请求体原址重试。
		if api != proxysupport.OpenAIResponses && proxysupport.IsToolError(content) {
			if !context.upstreamCalls.hasRemaining() {
				context.upstreamCalls.take()
				_ = response.Body.Close()
				h.recordUpstreamResponse(context, key, response.StatusCode, response.Header,
					content, durationMS, false, false)
				return attemptOutcome{response: errorResponseFromContent(
					response.StatusCode, content, context.Path == "messages")}
			}
			h.recordUpstreamResponse(context, key, response.StatusCode, response.Header,
				content, durationMS, true, false)
			_ = response.Body.Close()
			// FlatPayload（multipart）没有 tools 可过滤，仍按字节透传（model 那一个
			// 字段按路由改写，见 flatUpstreamBody）。
			var filteredBody []byte
			var filteredErr error
			if context.FlatPayload {
				filteredBody, filteredErr = flatUpstreamBody(context, upstreamModelID)
			} else {
				filteredBody, filteredErr = proxysupport.UpstreamBodyWithFilteredTools(
					context.OriginalRaw, context.Payload, upstreamModelID, context.Config,
					context.IsStream, context.ModelID, context.TaskParams, api)
			}
			if filteredErr != nil {
				h.logUpstreamNotSent(context, key, "构造上游请求体失败: "+filteredErr.Error())
				return attemptOutcome{response: errorResponseFromContent(
					response.StatusCode, content, context.Path == "messages")}
			}
			firstSend := activeRouteTrace(context.Request)
			var originalTrace *routetrace.Final
			if firstSend != nil {
				originalTrace = firstSend.lastSend
			}
			retryStarted := context.now()
			retryResponse, retryErr := h.sendUpstream(
				context, key, false, upstreamURL, upstreamHeaders(context, key.APIKey), filteredBody)
			retryFinished := context.now()
			retryDuration := elapsedMS(retryStarted, retryFinished)
			if retryErr != nil {
				// 返回原始 400；只有重试真正发起后才记录失败并影响 key。
				h.recordUpstreamFailure(context, key, retryErr, retryDuration, false)
				if firstSend != nil {
					firstSend.lastSend = originalTrace
				}
				return attemptOutcome{response: errorResponseFromContent(
					response.StatusCode, content, context.Path == "messages")}
			}
			// 过滤工具后的重试请求同样是上游调用，无论成败它的响应头都要投递。
			h.observeUpstreamQuota(key, retryResponse, retryStarted)
			if retryResponse.StatusCode < 400 {
				response = retryResponse
				durationMS = retryDuration
				started = retryStarted
			} else {
				retryContent, _ := io.ReadAll(retryResponse.Body)
				_ = retryResponse.Body.Close()
				if downstreamCanceled(context) {
					h.recordDownstreamCancellation(context, key, &retryResponse.StatusCode, retryContent, retryDuration)
					if firstSend != nil {
						firstSend.lastSend = originalTrace
					}
					return attemptOutcome{response: errorResponseFromContent(
						response.StatusCode, content, context.Path == "messages")}
				}
				h.recordUpstreamResponse(context, key, retryResponse.StatusCode,
					retryResponse.Header, retryContent, retryDuration, false, false)
				if firstSend != nil {
					firstSend.lastSend = originalTrace
				}
				return attemptOutcome{response: errorResponseFromContent(
					response.StatusCode, content, context.Path == "messages")}
			}
		} else {
			_ = response.Body.Close()
			h.recordUpstreamResponse(context, key, response.StatusCode, response.Header,
				content, durationMS, false, false)
			return attemptOutcome{response: errorResponseFromContent(
				response.StatusCode, content, context.Path == "messages")}
		}
	}

	if context.IsStream {
		if response.StatusCode != http.StatusOK {
			// 流式分支里的非 200：只有 2xx-非-200 与 3xx 能走到这里（>=400 在上面早退，
			// 可重试状态码在更上面就返回了），而它们**读不得体**——这段响应体正是要转发
			// 给下游的流。判据是「非 200 一律留痕」，所以这里单独补一条，原因只能来自
			// 响应头（见 streamingNonOKReason）。
			h.logUpstreamNotOK(context, key, response.StatusCode,
				streamingNonOKReason(response), durationMS, false)
		}
		return attemptOutcome{stream: h.streamingResponse(
			context, key, response, upstreamURL, started, useNative)}
	}
	result, retryError := h.bufferedResponse(
		context, key, response, durationMS, useNative, attemptIndex)
	if retryError != nil {
		// 2xx 空响应：重试有意义——上游账号的轮换发生在上游网关（CPA）内部，同一
		// 把 key 的下一轮请求经常直接命中另一个账号（实测同一分钟内的空响应请求与
		// 正常请求就落在不同账号上）。这与首字节超时那类「原地重试没有新信息」的
		// 失败不同，因此 retrySameKey 取 true。
		return attemptOutcome{retryErr: retryError, retrySameKey: true}
	}
	return attemptOutcome{response: result}
}

// attemptOutcome 是一次尝试的结果。
//
// 对应参照实现的 AttemptOutcome（proxy_handler.py:94）。response 与 stream 二选
// 一非空：非流式已经在内存里（可以随意检查状态码），流式则是一个待执行的写函数
// （状态码一旦写出去就不能再改，因此没有可读的 status 字段）。
type attemptOutcome struct {
	response attempt
	retryErr attempt
	stream   *streamResponse

	// retrySameKey 为 false 表示「上游慢到首字节超时」，用同一个 key 原地重试没有
	// 意义（proxy_handler.py:99）。其余失败都为 true。
	retrySameKey bool
}

// selectKey 挑一个 key，或返回错误响应。
//
// 移植 proxy_handler.py:387。两处异常各自对应一个响应：
//   - KeyError ⇒ 404「模型未配置」；
//   - RuntimeError ⇒（访问密钥且指定了 key 时）403，否则 503 且异常文本原样回给调用方
//     （key_pool.py 的文案如「模型 X 没有可用 key」是对外契约）。
func (h *Handler) selectKey(context *RequestContext, excluded map[string]bool) (*config.KeyConfig, attempt) {
	pool := context.pool()
	trace := activeRouteTrace(context.Request)
	if context.RequestedKeyName != nil && *context.RequestedKeyName != "" {
		key, err := traceNamedKey(trace, context, pool, *context.RequestedKeyName)
		if err != nil {
			return nil, h.keySelectionFailure(context, err)
		}
		if err := pool.AcquireKey(context.ModelID, key.Name); err != nil {
			traceSpecified(trace, context, key, err)
			return nil, h.keySelectionFailure(context, err)
		}
		traceSpecified(trace, context, key, nil)
		return &key, nil
	}
	excludedNames := make([]string, 0, len(excluded))
	for name := range excluded {
		excludedNames = append(excludedNames, name)
	}
	affinity := ""
	if context.CacheAffinityKey != nil {
		affinity = *context.CacheAffinityKey
	}
	key, err := traceNextKey(trace, context, pool, excludedNames, affinity)
	if err != nil {
		return nil, h.keySelectionFailure(context, err)
	}
	return &key, nil
}

// keySelectionFailure 把选 key 的错误折算成下游响应。
//
// 判定的依据是 keypool 的哨兵错误：`ErrUnknownModel` 对应 Python 的
// `KeyError(model_id)`（⇒ 404「模型未配置」），`ErrNoUsableKey` 对应
// `RuntimeError("模型 X 没有可用 key")`（⇒ 503，文本原样回给调用方）。用哨兵错误
// 而不是 Python 的异常类做分支，因为后者是实现细节。参照实现没有的两个哨兵各有
// 自己的落点：`ErrConcurrencyLimited` ⇒ 429（配置正确，只是排满了），
// `ErrQuotaFrozen` ⇒ 503（配置正确，额度用完了，见下方分支）。
//
// 503 的分支多记一条日志（**有意增补**）：余额不足的账号被全部限流之后，这里就是
// 调用方看到 503 的唯一原因，「模型 X 没有可用 key」这句话本身指不出该去充值——而
// 对外文案是既定契约，不能为了塞进原因就改它。计数取自 keypool 的同一份判定，因此
// 日志里的数字与真正被排除的候选恒等。
func (h *Handler) keySelectionFailure(context *RequestContext, err error) attempt {
	if endpoint.IsGemini(context.Path) {
		switch {
		case errors.Is(err, keypool.ErrUnknownModel) || errors.Is(err, keypool.ErrNoUnifiedModel):
			return geminiResult(http.StatusNotFound)
		case errors.Is(err, keypool.ErrConcurrencyLimited):
			return geminiResult(http.StatusTooManyRequests)
		case errors.Is(err, keypool.ErrQuotaFrozen):
			return geminiResult(http.StatusServiceUnavailable)
		case context.AccessKey != nil && context.RequestedKeyName != nil && *context.RequestedKeyName != "":
			return geminiResult(http.StatusForbidden)
		default:
			return geminiResult(http.StatusServiceUnavailable)
		}
	}
	if errors.Is(err, keypool.ErrUnknownModel) || errors.Is(err, keypool.ErrNoUnifiedModel) {
		h.logModelNotConfigured(context.Path, context.RequestedModelID, context.ModelID,
			context.Workspace, "key_selection_failed")
		return jsonResult(http.StatusNotFound, jsonErrorResponse(
			"模型 "+context.RequestedModelID+" 未配置；请先在 AMKR 的模型设置中配置该模型"))
	}
	// 并发上限是**自己配的**，因此与「没有可用 key」是两回事：配置完全正确，只是此刻
	// 排满了。用 429（而不是 503）把这两件事分开——调用方可以稍后重试，按状态码告警的
	// 监控也不该把一次正常限流报成「没有可用 key」。
	if errors.Is(err, keypool.ErrConcurrencyLimited) {
		h.logger.Warn("并发已达上限",
			"model_id", context.ModelID,
			"requested_model_id", context.RequestedModelID,
			"path", "/v1/"+context.Path,
			"workspace", context.Workspace,
			"reason", err.Error())
		return jsonResult(http.StatusTooManyRequests, jsonErrorResponse(err.Error()))
	}
	// 额度冻结是**临时**状态而不是配置问题（窗口耗尽 → 自动冻结 → 重置或观测到余额
	// 后自动解除），所以状态码与「没有可用 key」相同（503：调用方确实拿不到这次响应，
	// 也没有自己能改的配置），但文案**必须**用错误原文——它已经指出是额度冻结、哪把
	// Key、什么原因（含窗口与重置时间），而「模型 X 没有可用 key」会把人引向配置。
	//
	// 判定放在访问密钥的 403 分支之前：点名一把被冻结的 Key 时，真实原因是额度而不是
	// 权限，说成「无权访问」会让人去查凭据清单。
	if errors.Is(err, keypool.ErrQuotaFrozen) {
		h.logQuotaFrozen(context.Path, context.RequestedModelID, context.ModelID,
			context.Workspace, err)
		return jsonResult(http.StatusServiceUnavailable, jsonErrorResponse(err.Error()))
	}
	if context.AccessKey != nil && context.RequestedKeyName != nil && *context.RequestedKeyName != "" {
		h.logModelNotConfigured(context.Path, context.RequestedModelID, context.ModelID,
			context.Workspace, "key_selection_forbidden")
		return jsonResult(http.StatusForbidden, jsonErrorResponse(
			"访问密钥 "+context.AccessKey.Name+" 无权访问模型 key: "+context.RequestedModelName+
				"["+*context.RequestedKeyName+"]"))
	}
	if limited, total := context.pool().BalanceLimitedKeys(context.ModelID, context.AccessKey); limited > 0 {
		// 分两种说法：全都被限流时原因就是余额；只有一部分时，余额只是「候选少了」
		// 的原因之一，把它说成唯一原因会让人查错方向。
		reason := "部分候选 Key 因账号余额不足被限流，其余候选也不可用"
		if limited == total {
			reason = "全部候选 Key 的账号余额不足，已被自动限流"
		}
		h.logger.Warn("没有可用 key",
			"model_id", context.ModelID,
			"requested_model_id", context.RequestedModelID,
			"key_count", total,
			"balance_limited", limited,
			"path", "/v1/"+context.Path,
			"workspace", context.Workspace,
			"reason", reason)
	} else {
		h.logger.Warn("没有可用 key",
			"model_id", context.ModelID,
			"requested_model_id", context.RequestedModelID,
			"path", "/v1/"+context.Path,
			"workspace", context.Workspace,
			"reason", err.Error())
	}
	return jsonResult(http.StatusServiceUnavailable, jsonErrorResponse(err.Error()))
}

// allCandidatesBalanceLimited 报告该模型的候选是否**全部**处于欠费限流中。
//
// 判据与 keySelectionFailure 的日志同源（都问 keypool 要一份计数），因此日志里那句
// 「全部候选 Key 的账号余额不足」与这里的返回恒等——两处各算一份迟早会漂移。
// 无候选（total == 0）时为假：那是别的失败（未知模型、作用域过滤后为空），不该被
// 说成余额问题。
func (h *Handler) allCandidatesBalanceLimited(context *RequestContext) bool {
	limited, total := context.pool().BalanceLimitedKeys(context.ModelID, context.AccessKey)
	return total > 0 && limited == total
}

// hasRoute 报告显式配置了某个方言的上游路由。
func hasRoute(routes map[string]string, mode string) bool {
	_, ok := routes[mode]
	return ok
}

// isUnsupportedEndpointStatus 报告状态码是否意味着「原生端点不存在」。
//
// 只有 404/405/501 判为不支持；401/403/429/5xx 都说明端点存在
// （proxy_support.py:507）。
func isUnsupportedEndpointStatus(statusCode int) bool {
	for _, candidate := range proxysupport.UnsupportedEndpointStatusCodes {
		if candidate == statusCode {
			return true
		}
	}
	return false
}

// logNativeFallback 记录原生端点回退到 chat/completions。
//
// 5xx 用 Error 级别、其余用 Warn，对齐参照实现（proxy_handler.py:591）。这条日志
// 是排查「为什么我的 Anthropic 请求变成了 OpenAI 格式」的唯一线索。
func (h *Handler) logNativeFallback(key config.KeyConfig, statusCode int, url, upstreamPath string) {
	attributes := []any{
		"status", statusCode,
		"base_url", logOrigin(key.BaseURL),
		"upstream_path", strings.SplitN(upstreamPath, "?", 2)[0],
		"upstream_url", logOrigin(url),
	}
	if statusCode >= 500 {
		h.logger.Error("原生端点不支持，回退到 chat/completions", attributes...)
		return
	}
	h.logger.Warn("原生端点不支持，回退到 chat/completions", attributes...)
}

// sendUpstream 发起一次上游请求。
//
// 时间预算的三层语义（proxy_handler.py:536）：
//   - 流式：等到**响应头**的窗口由 upstream.Client 的 FirstByteTimeout 约束
//     （装配时取自 config.stream_first_byte_timeout）；
//   - 响应体的首块由 runtime.IterStreamBytes 的绝对 deadline 约束；
//   - 之后每块各自重置 idle timeout，且没有总时长上限。
//
// 本函数只负责第一层；第二、三层在 pumpUpstream 里。
func (h *Handler) sendUpstream(context *RequestContext, key config.KeyConfig, native bool, upstreamURL string, headers map[string]string, body []byte) (*http.Response, error) {
	if err := contextOf(context.Request).Err(); err != nil {
		return nil, &upstreamNotSentError{err: err}
	}
	client := upstreamClientOf(context.Runtime)
	if client == nil {
		return nil, &upstreamNotSentError{err: errors.New("上游客户端未装配")}
	}
	request, err := newUpstreamRequest(context, upstreamURL, headers, body)
	if err != nil {
		return nil, &upstreamNotSentError{err: err}
	}
	if err := contextOf(context.Request).Err(); err != nil {
		return nil, &upstreamNotSentError{err: err}
	}
	if !context.upstreamCalls.take() {
		return nil, &upstreamNotSentError{err: &upstreamCapError{message: context.upstreamCalls.exhaustedMessage()}}
	}
	trace := activeRouteTrace(context.Request)
	if trace == nil {
		if context.IsStream {
			return client.DoStream(request)
		}
		return client.Do(request)
	}
	trace.beginSend(context, key, native)
	var response *http.Response
	if context.IsStream {
		response, err = client.DoStream(request)
	} else {
		response, err = client.Do(request)
	}
	if response != nil {
		trace.received(context, response.StatusCode)
	}
	return response, err
}

// observeUpstreamQuota 把一次上游响应的响应头投递给额度观察点（失败安全）。
//
// 这是额度冻结的 L3 被动信号入口：**只投递**响应头，不做解析、不做 IO、不阻塞——
// 解析与落盘在 observer 侧（后台循环）完成，代理请求路径不能为额度统计付出延迟。
// observer 为 nil（未装配，或配置里关掉了该机制）时整体短路，行为与改动前一致。
//
// 调用点必须覆盖**每一次**拿到上游响应的地方：主请求、原生端点回退请求、工具过滤
// 重试请求、能力探测请求。漏掉任何一个，那条分支上的额度信号就永远看不到，而现象
// 只是「冻结偶尔不生效」——极难排查，所以这个函数放在 sendUpstream 旁边，与调用点
// 一一对应（见 retry.go 与 probe.go）。
func (h *Handler) observeUpstreamQuota(key config.KeyConfig, response *http.Response, started time.Time) {
	if h.quotaObserver == nil || response == nil {
		return
	}
	h.quotaObserver.ObserveUpstreamQuotaAt(key.Provider, key.Name, response.Header, started)
}

// newUpstreamRequest 构造上游请求。
//
// query string 走 reencodeQuery：参照实现把 Starlette 的 query_params 交给 httpx
// 的 params（proxy_support.py:355），httpx 对 Mapping 会 urlencode，因此**不是**
// 字节级透传。实测规则与理由见 query.go 顶部注释——这是与迁移方案 §4.5
// 「query string 原样转发」表述不符的一处，以参照实现为准。
func newUpstreamRequest(context *RequestContext, upstreamURL string, headers map[string]string, body []byte) (*http.Request, error) {
	target := upstreamURL
	if rawQuery := context.Request.URL.RawQuery; rawQuery != "" && !endpoint.IsGemini(context.Path) && endpoint.FamilyOf(context.Path) != endpoint.FamilyTavily {
		target += "?" + reencodeQuery(rawQuery)
	}
	request, err := http.NewRequestWithContext(
		contextOf(context.Request), context.Request.Method, target, bytes.NewReader(body))
	if err != nil {
		// 原始解析错误可能包含 URL 凭据，日志不应泄漏。
		return nil, errors.New("构造上游请求失败，请检查供应商地址")
	}
	for key, value := range headers {
		request.Header.Set(key, value)
	}
	if activeRouteTrace(context.Request) != nil {
		request.Header.Del(traceHeader)
	}
	if err := validateUpstreamRequest(request); err != nil {
		return nil, err
	}
	return request, nil
}

// net/http 会在发送前拒绝这类请求，不能把它们记成上游故障。
func validateUpstreamRequest(request *http.Request) error {
	if (request.URL.Scheme != "http" && request.URL.Scheme != "https") || request.URL.Hostname() == "" {
		return errors.New("上游地址无效")
	}
	for _, values := range request.Header {
		for _, value := range values {
			if strings.IndexFunc(value, func(r rune) bool { return r < 32 && r != '\t' || r == 127 }) >= 0 {
				return errors.New("上游请求头无效")
			}
		}
	}
	return nil
}

// upstreamHeaders 构造上游请求头。
//
// net/http 的 http.Header 已经把键规范成 CanonicalMIMEHeaderKey，因此这里直接交给
// proxysupport（它按**传入的键大小写**保留）。**已知差异**：Starlette 能同时看到
// "X-Multi" 与 "x-multi" 两个键，Go 侧已被 http.Header 合并为一个——只影响「调用
// 方故意用两种大小写发同一个头」的畸形请求。
func upstreamHeaders(context *RequestContext, apiKey string) map[string]string {
	if endpoint.FamilyOf(context.Path) == endpoint.FamilyTavily {
		return map[string]string{"Authorization": "Bearer " + apiKey, "Content-Type": "application/json", "Accept-Encoding": "identity"}
	}
	if endpoint.IsGemini(context.Path) {
		return proxysupport.GeminiUpstreamHeaders(context.Request.Header, apiKey, context.IsStream)
	}
	return proxysupport.UpstreamHeaders(map[string][]string(context.Request.Header), apiKey)
}

// upstreamNotSentError 标记确定尚未进入 HTTP 客户端的失败，避免误记上游统计。
type upstreamNotSentError struct{ err error }

func (e *upstreamNotSentError) Error() string { return e.err.Error() }
func (e *upstreamNotSentError) Unwrap() error { return e.err }

// upstreamCapError 表示上游调用次数达到上限。
type upstreamCapError struct{ message string }

func (e *upstreamCapError) Error() string { return e.message }

// classifyOutcome 把 Go 的上游错误折算成「Python 异常类名 + 是否可原地重试」。
//
// 参照实现用 `exc.__class__.__name__` 填进错误文案（proxy_handler.py:566），并用
// `isinstance(exc, UpstreamFirstByteTimeout)` 判断能否原地重试。Go 没有同一个异常
// 树，因此用 upstream.Classify 折算；文案保留 Python 的类名，因为它是**对外契约**
// （错误体里的 `上游请求失败: ReadTimeout` 会被客户端解析）。
func classifyOutcome(err error) (string, bool) {
	var capError *upstreamCapError
	if errors.As(err, &capError) {
		return "ConnectError", false
	}
	switch upstreamClassify(err) {
	case causeTimeout:
		return "ReadTimeout", false
	case causeConnection, causeDNS, causeTLS:
		return "ConnectError", true
	}
	return "RequestError", true
}

// DefaultExtractUsage 从上游响应体里取出 usage 对象。
//
// 移植 metrics.extract_usage（metrics.py:1054）：依次看顶层 usage、response.usage、
// message.usage，只接受对象。**只认对象**这一点很关键——`usage` 是数组或字符串时
// 参照实现返回 None，而不是把它交给归一化逻辑。
func DefaultExtractUsage(body *canonical.Value) *canonical.Value {
	if body == nil || !body.IsObject() {
		return nil
	}
	if usage := body.Lookup("usage"); usage.IsObject() {
		return usage
	}
	if response := body.Lookup("response"); response.IsObject() {
		if usage := response.Lookup("usage"); usage.IsObject() {
			return usage
		}
	}
	if message := body.Lookup("message"); message.IsObject() {
		if usage := message.Lookup("usage"); usage.IsObject() {
			return usage
		}
	}
	return nil
}

// parseJSONOrNil 解析上游响应体为 JSON；失败或为空时返回 nil。
//
// 对应参照实现的 _json_bytes（proxy_support.py:459）：空体、非法 JSON 都返回 None，
// 而不是空对象。
func parseJSONOrNil(content []byte) *canonical.Value {
	if len(content) == 0 {
		return nil
	}
	value, err := canonical.Parse(content)
	if err != nil {
		return nil
	}
	return value
}

// errorResponseFromContent 把上游错误体折算成下游的错误信封。
//
// 参照实现的 _json_error_response_from_content（proxy_support.py:389）返回的
// JSONResponse **不带**上游响应头，因此这里也不带。
func errorResponseFromContent(statusCode int, content []byte, anthropic bool) *attemptResult {
	return jsonResult(statusCode,
		proxysupport.JSONErrorResponseFromContent(statusCode, content, anthropic))
}

// recordUpstreamResponse 写一条带上游响应的指标行，按状态码回写 key 健康，并把非
// 200 的响应记录成日志里的一条 WARNING。
//
// 移植 proxy_handler.py:1040。顺序固定：先写指标、再回写健康。状态码 <400 记成功
// （**删除**冷却状态）；可重试状态码记失败（可能进入冷却）。
//
// 这里是上游响应体的汇合点：非流式的 bufferedResponse、流式的 >=400 分支、可重试
// 分支、工具重试分支都经这里，所以非 200 的告警挂在这里不会漏掉它们。两处**不**经
// 这里，各有原因：流式且状态码 <400 的响应（体要转发给下游，在 executeAttempt 的
// 流式分支单独记），以及能力探测（probe.go 有自己的日志，状态码就在里面）。
func (h *Handler) recordUpstreamResponse(
	context *RequestContext,
	key config.KeyConfig,
	statusCode int,
	headers http.Header,
	content []byte,
	durationMS int64,
	retried bool,
	failed bool,
) {
	status := statusCode
	if downstreamCanceled(context) {
		h.recordDownstreamCancellation(context, key, &status, content, durationMS)
		return
	}
	payload := parseJSONOrNil(content)
	path := context.Path
	if (path == "messages" || path == "responses") && payload.Lookup("choices").IsArray() {
		path = "chat/completions"
	}
	h.recordMetric(context, key, MetricRecord{
		StatusCode:   &status,
		Usage:        billingUsage(h.extract(payload), payload, path),
		EmptyOutput:  !failed && statusCode >= 200 && statusCode < 300 && isChatPath(path) && normalEmptyJSON(path, payload),
		Retried:      retried,
		Failed:       failed,
		DurationMS:   durationMS,
		FirstTokenMS: durationMS,
	})
	if statusCode != http.StatusOK {
		h.logUpstreamNotOK(context, key, statusCode,
			upstreamReasonText(content), durationMS, retried)
	}
	h.recordKeyHealthFromResponse(context, key, statusCode, headers, content)
}

// recordKeyHealthFromResponse 是 recordUpstreamResponse 的 key 健康回写部分（单独抽出
// 供媒体适配路径在记录自己的最终状态指标后复用同一套余额/冷却/恢复规则）。
func (h *Handler) recordKeyHealthFromResponse(context *RequestContext, key config.KeyConfig, statusCode int, headers http.Header, content []byte) {
	if statusCode < 400 {
		// 成功时先看是不是「欠费刚恢复」。顺序不可交换：MarkSuccess 会清掉欠费状态，
		// 清完再问就永远问不出「它刚刚还是欠费的」。
		//
		// 判据必须是**有没有欠费记录**，而不是「窗口还没到期」：最主要的恢复路径是
		// 「窗口到期 → 半开放行 → 这次成功」，那时窗口早就过了，用窗口判定的话这条
		// 恢复日志永远不会出现，而它是「自动恢复」唯一的对外观测面。
		if state, found := context.pool().BalanceState(context.ModelID, key.Name); found {
			h.logBalanceRecovered(context, key, state)
		}
		context.pool().MarkSuccess(context.ModelID, key.Name)
		return
	}
	if tavilyQuotaExceeded(context.Path, statusCode) || keypool.InsufficientBalance(statusCode, content) {
		// 余额不足**不**走普通失败计数：它不是「这次不巧」，而是「这个账号现在一定
		// 不行」。走那条路会让一次欠费既占掉失败名额，又只拿到普通冷却（上限 300 秒），
		// 然后每 5 分钟重来一遍——这正是要修的行为。
		reason := context.logReason(balanceReason(statusCode, content))
		window, attempts := context.pool().MarkBalanceExhausted(context.ModelID, key.Name, reason)
		if window > 0 {
			h.logBalanceExhausted(context, key, statusCode, reason, window, attempts)
			return
		}
		// 窗口为 0 有两种来路：`key_balance_cooldown_seconds` 取 0（用户显式关掉这项
		// 机制），或是这个 key 连账号标识都算不出来。两种情况下都必须**接着往下走**，
		// 不能因为「认出了欠费」反而比改动前更宽松——一个带欠费文案的 429 至少还该进
		// 普通冷却，这与「关掉机制 = 回到旧行为」的约定一致。
	}
	if retryableForPath(context.Path, statusCode) {
		retryAfter := runtime.RetryAfterSeconds(headers.Get("retry-after"), context.now())
		context.pool().MarkFailure(context.ModelID, key.Name, &statusCode, retryAfter)
	}
}

// recordEmptyCompletionAnomaly 记录一次「2xx 空响应（无 choices）」异常。
//
// 状态码保留上游的 2xx、但 success 记为失败：这正是这类故障原本最隐蔽的地方——
// 修之前它被记成 success=1、completion_tokens=0，看板与成功率都看不出来。retried
// 与 logUpstreamNotOK 的口径相同：true 表示 AMKR 还会在同一个目标上继续重试。
//
// **刻意不回写 key 健康**（不 MarkSuccess 也不 MarkFailure）：实测这类空响应来自
// 上游网关的瞬时抖动（同一 key 的相邻请求均正常），把一次抖动折算到 key 头上会让
// 整个账号进冷却，代价远大于收益。它与非 200 的区别也正在此：非 200 能归因到 key
// 或余额，空 200 归因不到。
func (h *Handler) recordEmptyCompletionAnomaly(
	context *RequestContext,
	key config.KeyConfig,
	statusCode int,
	content []byte,
	durationMS int64,
	retried bool,
) {
	status := statusCode
	h.recordMetric(context, key, MetricRecord{
		StatusCode:   &status,
		Usage:        h.extractUsage(content),
		Retried:      retried,
		Failed:       true,
		DurationMS:   durationMS,
		FirstTokenMS: durationMS,
	})
	h.logEmptyCompletion(context, key, statusCode, durationMS, retried)
}

// logEmptyCompletion 把一次「2xx 空响应」记成 WARNING。
//
// 与 logUpstreamNotOK 成对：那条管非 200，这条管「200 但什么都没回」。没有这条
// 日志，空响应在日志里完全不可见——调用方那边只有一句「响应中没有 choices」，
// 从这里往回追的人需要能看到它落在了哪个 provider / key / 上游模型上。
func (h *Handler) logEmptyCompletion(
	context *RequestContext,
	key config.KeyConfig,
	statusCode int,
	durationMS int64,
	retried bool,
) {
	h.logger.Warn("上游返回空响应（响应中没有 choices），已按故障处理",
		"status", statusCode,
		"model_id", context.ModelID,
		"requested_model_id", context.RequestedModelID,
		"key_name", key.Name,
		"provider", key.Provider,
		"base_url", logOrigin(key.BaseURL),
		"upstream_model", upstreamModelOr(context.ModelID, key.UpstreamModel),
		"workspace", context.Workspace,
		"path", "/v1/"+context.Path,
		"retried", retried,
		"duration_ms", durationMS)
}

// logBalanceExhausted 记录一次「账号余额不足，已自动限流」。
//
// 这条日志是这项机制唯一的对外观测面——Key 健康状态不通过 /health 或管理 API 暴露
// （见 docs/API.md）——因此判据必须写在里面：状态码、上游原话、限流窗口、第几次命中。
// 少了上游原话，读日志的人只能看到一个账号被挡在门外，却分不清是上游真欠费还是
// AMKR 认错了（判定是保守的字符串匹配，误伤概率不为零）。
func (h *Handler) logBalanceExhausted(
	context *RequestContext,
	key config.KeyConfig,
	statusCode int,
	reason string,
	window float64,
	attempts int,
) {
	h.logger.Warn("账号余额不足，已自动限流",
		"status", statusCode,
		"reason", reason,
		"key_name", key.Name,
		"provider", key.Provider,
		"base_url", logOrigin(key.BaseURL),
		"api_key_fingerprint", formatting.KeyFingerprint(key.APIKey),
		"model_id", context.ModelID,
		"requested_model_id", context.RequestedModelID,
		"workspace", context.Workspace,
		"cooldown_seconds", window,
		"attempts", attempts)
}

// logBalanceRecovered 记录「账号余额恢复，已重新参与路由」。
//
// 与上一条成对：一次成功请求就是「这个账号有钱了」的证据，这里如实报告它回到了路由里。
// 没有这条，日志上只会留下限流那一条，读的人会以为账号一直没恢复。带上欠费记录本身
// （命中的信号与累计次数），是为了让恢复日志与限流日志能对上号。
func (h *Handler) logBalanceRecovered(context *RequestContext, key config.KeyConfig, state keypool.BalanceState) {
	h.logger.Info("账号余额恢复，已重新参与路由",
		"reason", state.Reason,
		"attempts", state.Attempts,
		"key_name", key.Name,
		"provider", key.Provider,
		"base_url", logOrigin(key.BaseURL),
		"api_key_fingerprint", formatting.KeyFingerprint(key.APIKey),
		"model_id", context.ModelID,
		"workspace", context.Workspace)
}

// upstreamReasonLimit 是日志里「原因」字段的最大码点数。
//
// 上限不是可选项：这条日志要进 WebUI 的「服务日志」面板，而面板只取最近 64 KiB
// （/api/logs）。上游的 HTML 错误页动辄几十 KB，一条就能把面板里其它行冲掉。
// 300 个码点足够装下各类上游的标准错误文案。
const upstreamReasonLimit = 300

// logUpstreamNotOK 把一次非 200 的上游响应记成 WARNING，并带上可读的原因。
//
// **有意增补**：参照实现只在「原生端点回退」那一条分支上记日志，其余非 200 响应
// 只进指标库。于是上游为什么拒绝（429 的限流说明、401 的密钥提示、网关的错误页）
// 在日志里一个字都查不到，运维能看到的只有调用方那边报错。
//
// 三点刻意的取舍：
//   - **判据是 `!= 200` 而不是 `>= 400`**。本服务不跟随重定向（internal/upstream 的
//     noRedirect 复刻 httpx 的 follow_redirects=False），3xx 会原样回来：非流式从
//     bufferedResponse 汇进来，流式在 executeAttempt 的流式分支单独记。只要不是 200，
//     对调用方而言就是一次没有结果的推理，不能静默。
//   - **级别一律是 Warn**，不按 5xx 提升到 Error。既有的 logNativeFallback 对 5xx 用
//     Error 是照参照实现对齐的历史行为，而本告警的口径是「非 200 一律 warning」：
//     按状态码分叉只会让同一件事在日志里占两个级别。
//   - **retried 只描述这一轮**：true 表示 AMKR 还会在**同一个目标**上继续重试；false
//     不代表这是整次下游请求的最终结果——首选失败后仍可能切到统一模型/任务的备选
//     （handler.go 的 runFallback），那时日志里会出现第二条。
//
// 上游原因在压缩和截断前清洗；不改写参与重试判断或协议转换的响应正文。
func (h *Handler) logUpstreamNotOK(
	context *RequestContext,
	key config.KeyConfig,
	statusCode int,
	reason string,
	durationMS int64,
	retried bool,
) {
	h.logger.Warn("上游返回非 200 响应",
		"status", statusCode,
		"reason", context.logReason(reason),
		"model_id", context.ModelID,
		"requested_model_id", context.RequestedModelID,
		"key_name", key.Name,
		"provider", key.Provider,
		"base_url", logOrigin(key.BaseURL),
		"upstream_model", upstreamModelOr(context.ModelID, key.UpstreamModel),
		"workspace", context.Workspace,
		"path", "/v1/"+context.Path,
		"stream", context.IsStream,
		"retried", retried,
		"duration_ms", durationMS)
}

// upstreamReasonText 从上游响应体里抽出一句可读的原因。
//
// 候选顺序与 proxysupport.AnthropicErrorResponse 相同（error.message → error 字符串
// → 顶层 message），因为两者面对的是同一批上游错误体。但**接受规则不同，不能互相
// 替代**：这里只认非空字符串（message 是数字/布尔/数组时视作「不是一句话」，退到
// 原文），error 没有有效 message 时还会继续看顶层 message，而且完全不做协议转换——
// 调用方看到的错误体仍由 JSONErrorResponseFromContent 产出，它的兜底文案是「上游
// 请求失败」，拿它当原因会把「上游到底说了什么」抹掉，而那正是本次要补的东西。
//
// 空体给出明确文案而不是空串：日志里只剩一个 status 时，读的人分不清「上游什么都
// 没说」与「AMKR 没去读」。非 JSON（网关 HTML、纯文本）按 UTF-8 宽容解码后截断。
func upstreamReasonText(content []byte) string {
	if len(content) == 0 {
		return "响应体为空"
	}
	if data, err := canonical.Parse(content); err == nil {
		for _, candidate := range []*canonical.Value{
			data.Lookup("error").Lookup("message"),
			data.Lookup("error"),
			data.Lookup("message"),
		} {
			if !candidate.IsString() {
				continue
			}
			if strings.TrimSpace(candidate.Str) != "" {
				return candidate.Str
			}
		}
	}
	text := strings.ToValidUTF8(string(content), "\uFFFD")
	if strings.TrimSpace(text) == "" {
		return "响应体为空"
	}
	return text
}

// streamingNonOKReason 给「读不得体的流式非 200 响应」凑一句原因。
//
// 这类响应（2xx-非-200、3xx）的体是**下游要用的流**，读了就等于把它吞掉，因此原因
// 只能来自响应头：3xx 给出 Location——AMKR 不跟随重定向，得让人看见上游把请求指到
// 哪儿去了；其余只能说明体没有被读。
func streamingNonOKReason(response *http.Response) string {
	if location := response.Header.Get("location"); location != "" {
		return "上游要求重定向到 " + logOrigin(location) + "（AMKR 不跟随重定向）"
	}
	return "流式响应未读取响应体，无法给出上游原文"
}

// readableReason 归一化一句写进日志的原因：折叠空白 + 按码点截断。
//
// 折叠不负责「防止日志被拆成多行」——那由 logfiles 的 handler 对属性值做转义保证
// （见 internal/logfiles/handler.go），这里只是让换行与缩进在 64 KiB 的面板里更好读。
func readableReason(text string) string {
	return formatting.ShortText(collapseWhitespace(text), upstreamReasonLimit)
}

// collapseWhitespace 把连续空白折成一个空格并去掉首尾空白。
func collapseWhitespace(text string) string {
	return strings.Join(strings.Fields(text), " ")
}

// extractUsage 解析响应体并抽取 usage。
func (h *Handler) extractUsage(content []byte) *canonical.Value {
	return h.extract(parseJSONOrNil(content))
}

// downstreamCanceled 只看入站请求，不能把上游自己的超时当成客户端取消。
func downstreamCanceled(context *RequestContext) bool {
	return contextOf(context.Request).Err() != nil
}

func cancellationResultForPath(path string) *attemptResult {
	if endpoint.IsGemini(path) {
		return geminiResult(http.StatusBadGateway)
	}
	return downstreamCancellationResult()
}

func downstreamCancellationResult() *attemptResult {
	return jsonResult(http.StatusBadGateway, jsonErrorResponse("下游请求已取消"))
}

// recordDownstreamCancellation 保留已发生调用的状态与用量，但不改写 key 健康。
func (h *Handler) recordDownstreamCancellation(context *RequestContext, key config.KeyConfig, statusCode *int, content []byte, durationMS int64) {
	h.recordMetric(context, key, MetricRecord{
		StatusCode:   statusCode,
		Usage:        h.extractUsage(content),
		Failed:       true,
		DurationMS:   durationMS,
		FirstTokenMS: durationMS,
	})
	// Debug 而不是 Info：下游取消是客户端主动挂断，不是上游故障，而且这次调用本身
	// 已经由 recordMetric 的「上游调用失败」那行 Info 记下了。这里只补取消原因，
	// 属于排查细节。
	h.logger.Debug("downstream request canceled",
		"error", contextOf(context.Request).Err(),
		"model_id", context.ModelID,
		"key_name", key.Name,
		"provider", key.Provider,
		"path", "/v1/"+context.Path,
		"duration_ms", durationMS)
}

// recordUpstreamFailure 区分本地拒绝与已发起的调用，避免虚增指标或惩罚 key。
func (h *Handler) recordUpstreamFailure(context *RequestContext, key config.KeyConfig, err error, durationMS int64, retried bool) {
	var notSent *upstreamNotSentError
	if errors.As(err, &notSent) {
		h.logUpstreamNotSent(context, key, notSent.Error())
		return
	}
	if downstreamCanceled(context) {
		h.recordDownstreamCancellation(context, key, nil, nil, durationMS)
		return
	}
	h.recordMetric(context, key, MetricRecord{
		StatusCode:   nil,
		Retried:      retried,
		Failed:       true,
		DurationMS:   durationMS,
		FirstTokenMS: durationMS,
	})
	context.pool().MarkFailure(context.ModelID, key.Name, nil, nil)
}

func (h *Handler) logUpstreamNotSent(context *RequestContext, key config.KeyConfig, reason string) {
	if trace := activeRouteTrace(context.Request); trace != nil {
		code := "local_rejection"
		if downstreamCanceled(context) {
			code = "client_canceled"
		} else if context.upstreamCalls != nil && context.upstreamCalls.blocked {
			code = "budget_exhausted"
		}
		trace.event(routetrace.Event{Kind: "attempt", Stage: tracePtr(traceStage(context)), Reason: &code, Result: tracePtr("not_sent"), Sent: tracePtr(false), Target: traceKeyTarget(trace, context, key)})
	}
	h.logProbeNotSent(context, key, reason)
}

func (h *Handler) logProbeNotSent(context *RequestContext, key config.KeyConfig, reason string) {
	h.logger.Warn("请求未发往上游",
		"model_id", context.ModelID,
		"key_name", key.Name,
		"provider", key.Provider,
		"path", "/v1/"+context.Path,
		"workspace", context.Workspace,
		"reason", context.logReason(reason))
}

// recordMetric 是 MetricsSink 的薄包装，顺带补齐上下文派生的字段。
//
// 这样调用点只需要给出真正因分支而异的部分（状态码、usage、duration、retried、
// failed），其余字段的填充只有一个来源，避免某条分支漏填 provider/upstream_model。
func (h *Handler) recordMetric(context *RequestContext, key config.KeyConfig, record MetricRecord) {
	if trace := activeRouteTrace(context.Request); trace != nil {
		trace.recordAttempt(context, record)
	}
	record.ModelID = context.ModelID
	record.KeyName = key.Name
	record.RequestedModelID = context.RequestedModelID
	record.CallerType = context.CallerType
	provider := key.Provider
	record.ProviderID = &provider
	// pool_name 在本迁移里恒为 nil：v4 的 KeyConfig 没有 pool 字段，参照实现里
	// 的 key.pool 因此恒为 None（metrics.record 的 pool_name 可选参数）。
	record.PoolName = nil
	upstreamModel := upstreamModelOr(context.ModelID, key.UpstreamModel)
	record.UpstreamModelID = &upstreamModel
	// 工作空间已在读请求头时归一化（handler.go），这里直接沿用，不再判空。
	record.Workspace = context.Workspace
	// 访问密钥身份同样只在解析鉴权时确定（handler.go 的 authorize）。非访问密钥的
	// 请求保持空串，落库时不写 request_access_key 旁挂表。
	if context.AccessKey != nil {
		record.AccessKeyID = context.AccessKey.ID
	}
	// 请求来源同样只在这里填：流式与非流式两条路径最终都汇到本函数
	// （streamLifecycle 的 onFinish 也调用它），漏一处就会出现「流式请求没有来源」。
	if context.Request != nil {
		record.ClientAddr = context.Request.RemoteAddr
		record.UserAgent = context.Request.UserAgent()
	}
	// 请求形态（流式与否、API 格式、推理强度）同理：三个字段在 prepare 时就定了，
	// 每次尝试写下的都是同一份读数，重试不会让它们漂移。
	record.Stream = context.IsStream
	record.APIFormat = endpoint.APIFormat(context.Path)
	record.ReasoningEffort = context.ReasoningEffort
	if context.mediaObs.adapted {
		record.MediaAdapter = context.mediaObs.adapter
		record.MediaProfile = context.mediaObs.profile
		record.MediaDownstreamPath = endpoint.APIFormat(context.Path)
		record.UpstreamPath = context.mediaObs.upstreamPath
		record.UpstreamStatus = context.mediaObs.upstreamStatus
		record.ErrorStage = context.mediaObs.errorStage
		record.MediaDownloadMS = context.mediaObs.downloadMS
		record.MediaTaskID = context.mediaObs.taskID
		cred := key.CredentialName
		if cred == "" {
			cred = key.Name
		}
		record.CredentialName = cred
	}
	// 调用日志刻意排在 h.metrics == nil 短路**之前**：指标库是可选装配
	// （Options.Metrics 可为 nil），而「这次请求真的打了哪个上游、结果如何」是
	// 运维第一个要看的东西，没有指标库时更不能缺。此时上下文派生字段已经补齐，
	// 所以这一行与落库那份记录同源，不会出现两套口径。
	h.logUpstreamCall(key, record)
	if h.metrics == nil {
		return
	}
	record.QuotaEndpoint, record.QuotaCredential = quota.UsageIDs(key.BaseURL, key.APIKey)
	_ = h.metrics.Record(contextOf(context.Request), record)
}

// logUpstreamCall 为每一次真实的上游调用写一行 App 日志。
//
// 这一行就是访问日志降级之后「服务日志面板不空」的承担者：访问日志的 2xx/3xx 已经
// 降到 Debug（见 internal/server/accesslog.go），默认 info 级别下默认看得见的，
// 正是一次请求打到了哪个上游、用了哪把 key、耗时多久、成没成。
//
// 失败也用 Info 而不是 Warn/Error：上游非 200 的告警已经由 logUpstreamNotOK 单独
// 记过一条 Warn，这里再记一条 Warning 等于同一次失败打两遍告警，只会让真正的告警
// 被淹没。本函数的定位是**调用流水**，不是告警通道。
func (h *Handler) logUpstreamCall(key config.KeyConfig, record MetricRecord) {
	message := "上游调用完成"
	if record.Failed {
		message = "上游调用失败"
	}
	// 字段顺序即可读性：先定位（模型、哪把 key、哪个上游），再形态（流式与否、
	// 走哪条 API），最后结果（状态码、耗时、用量）。
	attrs := make([]any, 0, 24)
	attrs = append(attrs, "model_id", record.ModelID)
	// requested_model 只在**与生效模型不同**时才带：相同时两个字段完全重复，
	// 每条日志多一段无用文本，反而把真正的别名映射埋掉。
	if record.RequestedModelID != "" && record.RequestedModelID != record.ModelID {
		attrs = append(attrs, "requested_model", record.RequestedModelID)
	}
	attrs = append(attrs, "provider", key.Provider, "key_name", key.Name)
	if record.UpstreamModelID != nil {
		attrs = append(attrs, "upstream_model", *record.UpstreamModelID)
	}
	// status 为 nil 表示上游请求压根没拿到响应（连接失败、超时），此时省略而不是
	// 写 0：0 不是合法状态码，写出来会被当成异常读数。
	if record.StatusCode != nil {
		attrs = append(attrs, "status", *record.StatusCode)
	}
	attrs = append(attrs, "stream", record.Stream, "api_format", record.APIFormat,
		"duration_ms", record.DurationMS)
	// first_token_ms 只对流式有意义：非流式整段响应一次到齐，「首字节」就是总耗时，
	// 写出来只是把 duration_ms 抄一遍。
	if record.Stream {
		attrs = append(attrs, "first_token_ms", record.FirstTokenMS)
	}
	attrs = append(attrs, "retried", record.Retried)
	if record.EmptyOutput {
		attrs = append(attrs, "empty_output", true)
	}
	if record.Workspace != "" {
		attrs = append(attrs, "workspace", record.Workspace)
	}
	attrs = append(attrs, usageAttrs(record.Usage)...)
	if record.MediaAdapter != "" {
		attrs = append(attrs, "downstream_path", "/v1/"+record.MediaDownstreamPath,
			"upstream_path", record.UpstreamPath, "media_adapter", record.MediaAdapter,
			"media_profile", record.MediaProfile, "media_download_ms", record.MediaDownloadMS)
		if record.ErrorStage != "" {
			attrs = append(attrs, "error_stage", record.ErrorStage)
		}
		if record.MediaTaskID != "" {
			attrs = append(attrs, "task_id", record.MediaTaskID)
		}
		if record.CredentialName != "" {
			attrs = append(attrs, "credential_name", record.CredentialName)
		}
	}
	h.logger.Info(message, attrs...)
}

// usageAttrs 把 usage 里的 token 用量摊平成日志属性。
//
// 只认两套**同义键名**，不做任何折算：OpenAI 系的 prompt_tokens/completion_tokens
// 与 Anthropic 系的 input_tokens/output_tokens 指的是同一件事，前一套缺失就用后
// 一套。这一步必须做——上游 usage 是 DefaultExtractUsage 原样取出来的、没有归一化，
// 而「原生端点」（/v1/messages）是本服务的一等路径；少了它，这些调用在日志里一个
// token 字段都不会有，「上游调用完成」这行的用量信息就成了摆设。
//
// 刻意不做的部分，是缓存字段与 details 对象的折算（Anthropic 的计费口径要把
// cache_read/cache_creation 加回 input）：那是 internal/metrics 的 _normalize_usage
// 的职责，而本包不依赖存储层。internal/protocol 对 extract_usage 已有同款先例
// （见其注释：转换层不该依赖存储层，宁可重复十行）。日志要的是「这次调用报了多少」，
// 不是账单口径。
//
// total_tokens 缺失时用 prompt+completion 兜底：两个分量都读到了，和就是总数，不写
// 反而让 Anthropic 路径的「用量」永远空着。一个分量都读不到的字段一律不带——绝不
// 补 0 冒充读数。
func usageAttrs(usage *canonical.Value) []any {
	if !usage.IsObject() {
		return nil
	}
	prompt, promptOK := usageInt(usage, "prompt_tokens", "input_tokens")
	completion, completionOK := usageInt(usage, "completion_tokens", "output_tokens")
	total, totalOK := usageInt(usage, "total_tokens")
	if !totalOK && promptOK && completionOK {
		total, totalOK = prompt+completion, true
	}

	attrs := make([]any, 0, 6)
	if promptOK {
		attrs = append(attrs, "prompt_tokens", prompt)
	}
	if completionOK {
		attrs = append(attrs, "completion_tokens", completion)
	}
	if totalOK {
		attrs = append(attrs, "total_tokens", total)
	}
	return attrs
}

// usageInt 按顺序取第一个「存在且能解析成整数」的 token 字段。
//
// 多个键名是**同义写法**而不是回退链：OpenAI 与 Anthropic 各用一套，先命中的为准。
// 存在但解析不出整数（null、字符串、对象）的字段当成读不到，继续看下一个名字。
func usageInt(usage *canonical.Value, names ...string) (int64, bool) {
	for _, name := range names {
		value, present := usage.LookupOK(name)
		if !present {
			continue
		}
		if tokens, ok := value.AsInt(); ok {
			return tokens, true
		}
	}
	return 0, false
}

// upstreamModelOr 返回上游模型名，缺省时退回请求模型 ID。
//
// 参照实现到处写 `key.upstream_model or context.model_id`，包括指标行的
// upstream_model_id（proxy_handler.py:561）。
func upstreamModelOr(modelID, upstreamModel string) string {
	if upstreamModel != "" {
		return upstreamModel
	}
	return modelID
}

// elapsedMS 返回两个时刻之间的毫秒数。
//
// 用 roundHalfEven 而不是 time.Duration.Milliseconds()：Python 的 round 是银行家
// 舍入，而 .Milliseconds() 是**截断**。这是会写进指标库的数值，必须一致
// （同 streamLifecycle.ElapsedMS 的处理）。
func elapsedMS(started, finished time.Time) int64 {
	return roundHalfEven(finished.Sub(started).Seconds() * 1000)
}

// roundHalfEven 复刻 Python 的 round()（无 ndigits）：四舍六入五成双。
func roundHalfEven(value float64) int64 {
	floor := int64(value)
	remainder := value - float64(floor)
	switch {
	case remainder > 0.5:
		return floor + 1
	case remainder < 0.5:
		return floor
	}
	if floor%2 == 0 {
		return floor
	}
	return floor + 1
}
