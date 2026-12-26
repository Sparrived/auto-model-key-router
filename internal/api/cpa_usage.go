package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/Sparrived/auto-model-key-router/internal/metrics"
)

// GET 会从 CPA 出队。每批立即提交，完整排空才能把这一轮记为连续覆盖。
func collectCPAUsage(ctx context.Context, client cpaManagementClient, store *metrics.Store, instance string) (int, error) {
	if store == nil || instance == "" || client.http == nil || client.key == "" {
		return 0, errors.New("CPA 用量采集未就绪")
	}
	const path = "/v8/management/observability/usage/queue?count=200"
	var added int
	for range 5 {
		var raw []json.RawMessage
		if err := client.do(ctx, http.MethodGet, path, nil, &raw); err != nil {
			// 不能向状态页或日志传递上游错误正文、URL 或原始事件。
			var upstream *cpaManagementError
			if errors.As(err, &upstream) {
				return added, &cpaManagementError{status: upstream.status, text: "CPA 用量队列请求失败"}
			}
			if ctx.Err() != nil {
				return added, ctx.Err()
			}
			return added, errors.New("CPA 用量队列读取或解析失败")
		}
		if raw == nil || len(raw) > 200 {
			return added, errors.New("CPA 用量队列响应格式异常")
		}
		batch := make([]metrics.CPAExecution, 0, len(raw))
		for _, item := range raw {
			var e cpaUsageEvent
			if json.Unmarshal(item, &e) != nil {
				continue
			}
			if row, ok := e.execution(instance); ok {
				batch = append(batch, row)
			}
		}
		n, err := store.RecordCPAUsage(ctx, instance, batch)
		if err != nil {
			return added, errors.New("CPA 用量入库失败")
		}
		added += n
		if len(batch) != len(raw) {
			return added, errors.New("CPA 用量事件格式或归属不完整")
		}
		if len(raw) < 200 {
			return added, nil
		}
	}
	return added, errors.New("CPA 用量队列达到单轮上限，未确认排空")
}

// 仅解析归属、时间与计费所需的白名单字段；尤其不要保存 api_key、source 和 response_headers。
type cpaUsageEvent struct {
	ServiceTier          string `json:"service_tier"`
	EffectiveServiceTier string `json:"effective_service_tier"`
	ResponseServiceTier  string `json:"response_service_tier"`
	UpstreamServiceTier  string `json:"upstream_service_tier"`
	ImageDetails         struct {
		Resolution string `json:"resolution"`
		ImageSize  string `json:"image_size"`
		Size       string `json:"size"`
	} `json:"image_details"`

	Execution  string          `json:"execution_id"`
	AuthIndex  string          `json:"auth_index"`
	Timestamp  time.Time       `json:"timestamp"`
	LatencyMS  int64           `json:"latency_ms"`
	Model      string          `json:"model"`
	Provider   string          `json:"provider"`
	Executor   string          `json:"executor_type"`
	Failed     *bool           `json:"failed"`
	Endpoint   string          `json:"endpoint"`
	Generate   *bool           `json:"generate"`
	ImageCount json.RawMessage `json:"image_count"`
	Tools      struct {
		ImageCalls json.RawMessage `json:"image_generation_calls"`
	} `json:"tool_usage_details"`
	Breakdown *cpaUsageBreakdown `json:"token_breakdown"`
	Tokens    *cpaUsageTokens    `json:"tokens"`
}

type cpaUsageBreakdown struct {
	Version      int    `json:"schema_version"`
	Quality      string `json:"quality"`
	Total        int64  `json:"total_tokens"`
	Unclassified int64  `json:"unclassified_tokens"`
	Input        struct {
		Total int64 `json:"total_tokens"`
		Fresh int64 `json:"uncached_tokens"`
		Read  int64 `json:"cache_read_tokens"`
		Write int64 `json:"cache_write_tokens"`
	} `json:"input"`
	Output struct {
		Total     int64 `json:"total_tokens"`
		Ordinary  int64 `json:"non_reasoning_tokens"`
		Reasoning int64 `json:"reasoning_tokens"`
	} `json:"output"`
}

type cpaUsageTokens struct {
	ImageInput  *int64 `json:"image_input_tokens"`
	ImageOutput *int64 `json:"image_output_tokens"`
	ImageCached *int64 `json:"cached_image_tokens"`

	Input     *int64 `json:"input_tokens"`
	Output    *int64 `json:"output_tokens"`
	Read      *int64 `json:"cache_read_tokens"`
	Cached    int64  `json:"cached_tokens"`
	Write     int64  `json:"cache_creation_tokens"`
	Reasoning int64  `json:"reasoning_tokens"`
	Total     int64  `json:"total_tokens"`
}

func (e cpaUsageEvent) execution(instance string) (metrics.CPAExecution, bool) {
	account, id := strings.TrimSpace(e.AuthIndex), strings.TrimSpace(e.Execution)
	if account == "" || id == "" || e.Timestamp.Unix() <= 0 || e.Failed == nil {
		return metrics.CPAExecution{}, false
	}
	r, ok := e.usage()
	if !ok {
		r = metrics.QuotaRequest{Incomplete: true}
	}
	// CPA timestamp 是开始时刻，按执行结束时刻归集，避免长流式请求倒填到过早的窗口。
	if e.LatencyMS < 0 || e.LatencyMS > int64(24*time.Hour/time.Millisecond) {
		return metrics.CPAExecution{}, false
	}
	r.At = e.Timestamp.Add(time.Duration(e.LatencyMS) * time.Millisecond).Unix()
	r.Model = strings.TrimSpace(e.Model)
	if r.Model == "unknown" || len(r.Model) > 512 || strings.ContainsAny(r.Model, "\r\n\x00") {
		r.Model = ""
	}
	r.Success = !*e.Failed
	r.ImageRequest, r.ImageCount = e.imageOutput(r.Model, r.Success)
	// token_breakdown 负责总量，tokens 负责互相重叠的模态维度。即使用量总数缺失，
	// 已知的生成张数也有效。绝不能把 completion_tokens 或 prompt_media 当成输出图片。
	b := metrics.BillingDetails{Images: r.ImageCount,
		RequestedServiceTier: e.ServiceTier, EffectiveServiceTier: e.EffectiveServiceTier,
		ServiceTier: firstNonEmpty(e.ResponseServiceTier, e.UpstreamServiceTier),
		Resolution:  firstNonEmpty(e.ImageDetails.Resolution, e.ImageDetails.ImageSize, e.ImageDetails.Size)}
	if e.Tokens != nil {
		b.ImageInput = e.Tokens.ImageInput
		b.ImageOutput = e.Tokens.ImageOutput
		b.ImageCached = e.Tokens.ImageCached
	}
	r.Billing = b.Clean()
	return metrics.CPAExecution{Execution: quotaSeriesID(instance, id), Account: quotaSeriesID(instance, account), QuotaRequest: r}, true
}

// 只使用成功执行的顶层 image_count；请求的 n、缓存的图片参数及通用媒体数不能证明出图。
// 外部 CPA 可带 endpoint，托管 SDK 无此字段，缺数时仍按模型识别。旧数据不补一张。
func (e cpaUsageEvent) imageOutput(model string, success bool) (bool, *int64) {
	path := strings.TrimPrefix(strings.TrimSpace(e.Endpoint), "POST ")
	// Codex 可能在同一图像端点分别上报文本主模型和图片执行，只有未知模型才靠路径补判。
	kind := resourceKind(model)
	image := kind == "image" || ((kind == "unknown" || kind == "") && (path == "/v1/images/generations" || path == "/v1/images/edits"))
	if !success || (e.Generate != nil && !*e.Generate) || len(e.ImageCount) == 0 || len(e.Tools.ImageCalls) > 0 {
		return image, nil
	}
	var count *int64
	if json.Unmarshal(e.ImageCount, &count) != nil || count == nil || *count < 0 || *count > 1<<31-1 || (*count == 0 && !image) {
		return image, nil
	}
	return true, count
}

func validCPATokens(values ...int64) bool {
	for _, v := range values {
		if v < 0 || v > 1<<40 {
			return false
		}
	}
	return true
}

// 与 CPA sdk/cliproxy/usage/accounting.go 对齐。v2 的输入含缓存、输出含推理；
// 已标为不一致或未分类的账目不再退回旧字段，以免把缺失伪装成完整用量。
func (e cpaUsageEvent) usage() (metrics.QuotaRequest, bool) {
	var r metrics.QuotaRequest
	if b := e.Breakdown; b != nil {
		i, o := b.Input, b.Output
		if b.Version != 2 || b.Quality != "complete" || b.Unclassified != 0 || b.Total <= 0 ||
			!validCPATokens(i.Fresh, i.Read, i.Write, o.Ordinary, o.Reasoning, b.Total) ||
			i.Total != i.Fresh+i.Read+i.Write || o.Total != o.Ordinary+o.Reasoning || b.Total != i.Total+o.Total {
			return r, false
		}
		r.Prompt, r.Completion, r.CacheRead, r.CacheWrite = i.Total, o.Total, i.Read, i.Write
		return r, true
	}
	t := e.Tokens
	if t == nil || t.Input == nil || t.Output == nil {
		return r, false
	}
	r.Prompt, r.Completion, r.CacheRead, r.CacheWrite = *t.Input, *t.Output, t.Cached, t.Write
	if t.Read != nil {
		r.CacheRead = *t.Read
	}
	if !validCPATokens(r.Prompt, r.Completion, r.CacheRead, r.CacheWrite, t.Reasoning, t.Total) {
		return r, false
	}
	provider, executor := strings.ToLower(strings.TrimSpace(e.Provider)), strings.ToLower(strings.TrimSpace(e.Executor))
	if executor == "openaicompatexecutor" || strings.HasPrefix(provider, "openai-compatible-") {
		provider = "openai"
	}
	switch provider {
	case "claude", "anthropic":
		r.Prompt += r.CacheRead + r.CacheWrite
		r.Completion += t.Reasoning
	case "gemini", "gemini-cli", "antigravity", "vertex", "aistudio":
		r.Completion += t.Reasoning
	case "openai", "openai-compatibility", "codex", "xai", "grok", "kimi", "qwen", "deepseek", "openrouter":
		if t.Reasoning > r.Completion {
			return r, false
		}
	default:
		if r.CacheRead+r.CacheWrite+t.Reasoning > 0 {
			return r, false
		}
	}
	total := r.Prompt + r.Completion
	return r, total > 0 && r.CacheRead+r.CacheWrite <= r.Prompt && (t.Total == 0 || t.Total == total)
}
