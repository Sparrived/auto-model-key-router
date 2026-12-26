package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

// 永不序列化 SDK Record：其中有 APIKey、响应头、客户端地址、凭据来源等敏感数据。
type usageEvent struct {
	Tokens               *imageTokens  `json:"tokens,omitempty"`
	ServiceTier          string        `json:"service_tier,omitempty"`
	EffectiveServiceTier string        `json:"effective_service_tier,omitempty"`
	ResponseServiceTier  string        `json:"response_service_tier,omitempty"`
	ImageDetails         *imageDetails `json:"image_details,omitempty"`

	Execution  string               `json:"execution_id"`
	AuthIndex  string               `json:"auth_index"`
	Model      string               `json:"model"`
	Timestamp  time.Time            `json:"timestamp"`
	Failed     bool                 `json:"failed"`
	ImageCount *int64               `json:"image_count,omitempty"`
	Breakdown  usage.TokenBreakdown `json:"token_breakdown"`
}

// 与外部 CPA 的 tokenStats 同名，主程序用同一条解码路径；只发 SDK 明确提供的分类。
type imageTokens struct {
	Input  *int64 `json:"image_input_tokens,omitempty"`
	Cached *int64 `json:"cached_image_tokens,omitempty"`
	Output *int64 `json:"image_output_tokens,omitempty"`
}

type imageDetails struct {
	Resolution string `json:"resolution"`
}

var resolutionPattern = regexp.MustCompile(`^(?:[1-9][0-9]{1,4}p|[1-9][0-9]?(?:\.[0-9])?k|[1-9][0-9]{1,4}x[1-9][0-9]{1,4})$`)

func (e *usageEvent) attachDetails(r usage.Record) {
	d := r.Detail
	if d.ImageInputTokens != nil || d.CachedImageTokens != nil || d.ImageOutputTokens != nil {
		e.Tokens = &imageTokens{Input: usage.CloneInt64Ptr(d.ImageInputTokens), Cached: usage.CloneInt64Ptr(d.CachedImageTokens), Output: usage.CloneInt64Ptr(d.ImageOutputTokens)}
	}
	// RequestedImageDetails、EffectiveServiceTier 是请求期望，不能当作实际输出或实际档位。
	if d.ImageDetails != nil {
		for _, raw := range []string{d.ImageDetails.Resolution, d.ImageDetails.ImageSize, d.ImageDetails.Size} {
			v := strings.ToLower(strings.TrimSpace(raw))
			if resolutionPattern.MatchString(v) {
				e.ImageDetails = &imageDetails{Resolution: v}
				break
			}
		}
	}
	e.ServiceTier = knownTier(r.ServiceTier)
	e.EffectiveServiceTier = knownTier(r.EffectiveServiceTier)
	e.ResponseServiceTier = knownTier(r.ResponseServiceTier, d.ResponseServiceTier, d.UpstreamServiceTier)
	// SDK v8.1.35 将 xAI 视频的请求时长和实际时长都放在 AudioSeconds，无法区分，故不透传。
}

func knownTier(values ...string) string {
	for _, raw := range values {
		switch v := strings.ToLower(strings.TrimSpace(raw)); v {
		case "auto", "default", "standard", "priority", "flex", "batch", "fast", "ultrafast", "scale":
			return v
		}
	}
	return ""
}

// 未携带 event 的帧是心跳。序号检测管道丢帧，累计 dropped 检测回调缓冲区溢出。
type usageFrame struct {
	Session string      `json:"session"`
	Seq     uint64      `json:"seq"`
	At      int64       `json:"at"`
	Dropped uint64      `json:"dropped"`
	Event   *usageEvent `json:"event,omitempty"`
}

type usageStream struct {
	queue      chan usageFrame
	dropped    atomic.Uint64
	stop, done chan struct{}
}

func startUsage(service *cliproxy.Service, out io.Writer, proof string) *usageStream {
	s := &usageStream{queue: make(chan usageFrame, 256), stop: make(chan struct{}), done: make(chan struct{})}
	// 一个进程只有一个 SDK Service。禁用自带出队通道，避免重复持有含凭据的原始事件。
	usage.DefaultManager().SetQueueSink(nil)
	service.RegisterUsagePlugin(s)
	go s.write(out, proof)
	return s
}

func (s *usageStream) HandleUsage(_ context.Context, r usage.Record) {
	if r.Fail.StateOnly {
		return
	}
	at := time.Now()
	end := r.RequestedAt.Add(r.Latency)
	if r.RequestedAt.IsZero() {
		end = at
	}
	id, account := strings.TrimSpace(r.RequestID), strings.TrimSpace(r.AuthIndex)
	if id == "" || account == "" || len(id) > 128 || len(account) > 128 || len(r.Model) > 512 || r.Latency < 0 || end.After(at.Add(time.Second)) {
		s.dropped.Add(1)
		return
	}
	e := &usageEvent{Execution: id, AuthIndex: account, Model: r.Model, Timestamp: end.UTC(), Failed: r.Failed,
		Breakdown: usage.EnsureTokenBreakdownForProvider(r.Detail, r.Provider, r.ExecutorType).TokenBreakdown}
	e.attachDetails(r)
	// SDK 的普通工具记录也可能用调用次数填充 ImageCount；仅接受没有该歧义的成功输出。
	// 不转发请求参数、媒体总数（可能是视频）、提示词或原始工具记录。
	tools := r.Detail.ToolUsageDetails
	if count := r.Detail.ImageCount; !r.Failed && usage.GenerateEnabled(r.Generate) && count != nil && *count >= 0 && (tools == nil || tools.ImageGenerationCalls == nil) {
		e.ImageCount = usage.CloneInt64Ptr(count)
	}
	// SDK 的派发器串行调用插件，不能让宿主磁盘慢反压到整个 SDK 的事件处理。
	select {
	case s.queue <- usageFrame{At: at.Unix(), Dropped: s.dropped.Load(), Event: e}:
	default:
		s.dropped.Add(1)
	}
}

func (s *usageStream) write(out io.Writer, proof string) {
	defer close(s.done)
	prefix := "AMKR_USAGE " + proof + " "
	session := rand.Text()
	var seq uint64
	send := func(frame usageFrame) bool {
		seq++
		frame.Seq, frame.Session = seq, session
		data, err := json.Marshal(frame)
		if err != nil {
			return false
		}
		_, err = io.WriteString(out, prefix+string(data)+"\n")
		return err == nil
	}
	heartbeat := func() bool { return send(usageFrame{At: time.Now().Unix(), Dropped: s.dropped.Load()}) }
	if !heartbeat() {
		return
	}
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		select {
		case f := <-s.queue:
			if !send(f) {
				return
			}
		case <-tick.C:
			if len(s.queue) == 0 && !heartbeat() {
				return
			}
		case <-s.stop:
			for len(s.queue) > 0 {
				if !send(<-s.queue) {
					return
				}
			}
			return
		}
	}
}

func (s *usageStream) close() {
	close(s.stop)
	select {
	case <-s.done:
	case <-time.After(time.Second):
	}
}
