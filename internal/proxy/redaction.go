package proxy

import (
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/Sparrived/auto-model-key-router/internal/canonical"
	"github.com/Sparrived/auto-model-key-router/internal/config"
	"github.com/Sparrived/auto-model-key-router/internal/endpoint"
	"github.com/Sparrived/auto-model-key-router/internal/redact"
	"github.com/Sparrived/auto-model-key-router/internal/restore"
	"github.com/Sparrived/auto-model-key-router/internal/routetrace"
)

// 同一个处理器只缓存最近一份配置的只读规则。每次请求持有自己的快照；
// 热重载与并发中的旧流互不覆盖映射，旧规则不在全局累积。
type redactionCache struct {
	mu      sync.Mutex
	current *redactionRules
}

type redactionRules struct {
	cfg          *config.RouterConfig
	request, log redact.Factory
}

func (cache *redactionCache) forConfig(cfg *config.RouterConfig) *redactionRules {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.current == nil || cache.current.cfg != cfg {
		// 日志不能继承放行例外，关闭请求遮蔽时也要清洗上游回显。
		logs := cfg.CredentialRedaction
		logs.Exceptions = nil
		logs.Categories = config.RedactionBuiltinCategories
		cache.current = &redactionRules{
			cfg:     cfg,
			request: redact.NewFactory(cfg, cfg.CredentialRedaction),
			log:     redact.NewFactory(cfg, logs),
		}
	}
	return cache.current
}

// protectRequest 在调用方与原路由均获准后执行一次。此后重试、降级和备选路径
// 只读取同一请求快照，不允许从原始字节或其他请求的映射重新取回明文。
func (h *Handler) protectRequest(w http.ResponseWriter, c *RequestContext, tr *routeTraceWriter) bool {
	started := time.Now()
	policy := c.Config.CredentialRedaction
	action := policy.ActionFor(c.Workspace)
	scope := c.CallerType + "\x00" + c.Workspace
	if c.AccessKey != nil {
		// 访问密钥能自选工作空间头，但该头不能用来降低管理员的保护策略。
		action = policy.Action
		scope += "\x00" + c.AccessKey.ID
	}
	var counts map[string]int
	finish := func(result string) {
		tr.event(routetrace.Event{Kind: "redaction", Result: &result, Counts: counts, DurationMS: tracePtr(time.Since(started).Milliseconds())})
	}
	reject := func(status int, message string) bool {
		finish("error")
		writePrepareJSON(w, c.Path, status, jsonErrorResponse(message))
		return false
	}

	scanner, err := c.redaction.request(scope)
	if err != nil {
		return reject(http.StatusServiceUnavailable, "凭据检测不可用，请求未发送")
	}
	// mask 可以直接处理本请求独占的解析树；其他动作可能需要原样转发。
	body := c.Payload
	if action != "mask" {
		body = body.Clone()
	}
	if err := scanner.Apply(body); err != nil {
		return reject(http.StatusServiceUnavailable, "无法安全处理请求中的凭据，请求未发送")
	}
	counts = scanner.Counts()
	if len(counts) == 0 {
		finish("clean")
		return true
	}
	switch action {
	case "mask":
		c.OriginalRaw = []byte(canonical.DumpsOrdered(c.Payload))
		if policy.Restore && endpoint.IsChatFamily(endpoint.FamilyOf(c.Path)) {
			c.restoreValues = scanner.Mapping()
		}
	case "warn":
		h.logger.Warn("请求命中凭据规则，按警告策略原样转发", "counts", counts)
	case "block":
		finish(action)
		writePrepareJSON(w, c.Path, http.StatusBadRequest, jsonErrorResponse("请求包含受保护的凭据，已在本地拦截"))
		return false
	case "route":
		if !c.routeTrusted(tr) {
			return reject(http.StatusServiceUnavailable, "可信路由不可用或未获授权，请求未发送")
		}
	default:
		return reject(http.StatusServiceUnavailable, "凭据策略不可用，请求未发送")
	}
	finish(action)
	return true
}

func (c *RequestContext) trusts(key config.KeyConfig) bool {
	return key.Provider != "" && slices.Contains(c.Config.CredentialRedaction.TrustedProviders, key.Provider)
}

// 只认具体模型，不递归解析别名、任务或统一模型。校验整组可轮换 Key，
// 保留原调用方的权限过滤；任何未授权或未受信的候选都不能接到明文。
func (c *RequestContext) routeTrusted(tr *routeTraceWriter) bool {
	target := c.Config.CredentialRedaction.TrustedModel
	if target == "" || target == config.UNIFIED_MODEL_ID || (c.AccessKey != nil && !c.AccessKey.AllowsModel(target)) {
		return false
	}
	if c.CallerType == "workspace" {
		if allowed, limited := c.Config.WorkspaceAllowedModels(c.Workspace); limited && !allowed[target] {
			return false
		}
	}
	for _, model := range c.Config.Models {
		if model.ID != target {
			continue
		}
		for _, key := range model.Keys {
			if key.Enabled && !c.trusts(key) {
				return false
			}
		}
		count := traceCount(tr, c.pool(), c.Config, target, c.AccessKey, "primary/preflight")
		if count == 0 {
			return false
		}
		c.trustedOnly = true
		c.ModelID, c.RequestedKeyName, c.KeyCount = target, nil, count
		return true
	}
	return false
}

// 只在协议转换完成、准备写回调用方时还原；错误、健康判断与计费均看不到还原值。
func (out *attemptOutcome) restoreText(mapping map[string]string) {
	if len(mapping) == 0 {
		return
	}
	if r, ok := out.response.(*attemptResult); ok && r != nil && r.status == http.StatusOK {
		r.body = restore.JSON(r.body, mapping)
	}
	if s := out.stream; s != nil && s.code == http.StatusOK && isSSEMediaType(s.mediaType) {
		write := s.write
		s.write = func(w http.ResponseWriter) {
			writer := restore.Stream(w, mapping)
			defer writer.Close()
			write(writer)
		}
	}
}
