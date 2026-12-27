package main

import (
	"context"
	"crypto/hmac"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const (
	tierHeader = "X-Amkr-Codex-Tier"
	tierKey    = "amkr_service_tier_policy"
	tierPath   = "/amkr/service-tier-policies"
)

type tierHost struct {
	manager  *auth.Manager
	requests sync.Map // SDK 请求追踪号 → 仅在本次 HTTP 请求存活期间有效的档位记录
}

// 在翻译之后改最终请求，否则 Claude 的 speed=fast 会把标准或极速覆盖成 priority。
func configureTierRules(cfg *config.Config) {
	models := func(policy string) []config.PayloadModelRule {
		headers := map[string]string{tierHeader: policy}
		return []config.PayloadModelRule{
			{Name: "*", Protocol: "codex", Headers: headers},
			{Name: "*", Protocol: "openai-response", Headers: headers}, // /responses/compact
		}
	}
	cfg.Payload.Override = []config.PayloadRule{
		{Models: models("fast"), Params: map[string]any{"service_tier": "priority"}},
		{Models: models("ultrafast"), Params: map[string]any{"service_tier": "ultrafast"}},
	}
	cfg.Payload.Filter = []config.PayloadFilterRule{{Models: models("standard"), Params: []string{"service_tier"}}}
}

func tierEligible(a *auth.Auth) bool {
	return a != nil && a.Provider == "codex" && a.AuthKind() == auth.AuthKindOAuth &&
		a.AuthSourceKind() != auth.AuthSourceConfig && !auth.IsPluginVirtualAuth(a)
}

func tierPolicy(a *auth.Auth) string {
	policy, _ := a.Metadata[tierKey].(string)
	switch policy {
	case "standard", "fast", "ultrafast":
		return policy
	default:
		return "follow"
	}
}

func (h *tierHost) InterceptRequestAfterAuth(_ context.Context, req pluginapi.RequestInterceptRequest) pluginapi.RequestInterceptResponse {
	var out pluginapi.RequestInterceptResponse
	// 每次选号都使旧观察失效，包括改走非 Codex 执行器的重试。
	slot := h.tierSlot(req.TraceID)
	if slot != nil {
		slot.Store(nil)
	}
	// 重试或同一 WebSocket 的后续轮次可能沿用上一轮请求头，不沿用其账号决策。
	if req.Headers.Get(tierHeader) != "" {
		out.ClearHeaders = []string{tierHeader}
	}
	// 图片端点也可能借用 Codex 文本主模型，不应给专用生图请求加推理档位。
	if req.SourceFormat == "openai-image" || (req.ToFormat != "codex" && req.ToFormat != "openai-response") {
		return out
	}
	id, _ := req.Metadata[executor.SelectedAuthMetadataKey].(string)
	index, _ := req.Metadata[executor.SelectedAuthIndexMetadataKey].(string)
	a, ok := h.manager.GetByID(id)
	if !ok || !tierEligible(a) || index == "" || a.EnsureIndex() != index {
		return out
	}
	policy := tierPolicy(a)
	if slot != nil {
		slot.Store(newTierAttempt(index, policy))
	}
	if policy != "follow" {
		out.Headers = http.Header{tierHeader: {policy}}
	}
	return out
}

func (*tierHost) InterceptRequestBeforeAuth(context.Context, pluginapi.RequestInterceptRequest) pluginapi.RequestInterceptResponse {
	return pluginapi.RequestInterceptResponse{}
}

// 不拦截响应，避免 SDK 为此额外复制流式响应体。
func (*tierHost) HasResponseInterceptors() bool { return false }
func (*tierHost) HasStreamInterceptors() bool   { return false }
func (*tierHost) InterceptResponse(context.Context, pluginapi.ResponseInterceptRequest) pluginapi.ResponseInterceptResponse {
	return pluginapi.ResponseInterceptResponse{}
}
func (*tierHost) InterceptStreamChunk(context.Context, pluginapi.StreamChunkInterceptRequest) pluginapi.StreamChunkInterceptResponse {
	return pluginapi.StreamChunkInterceptResponse{}
}

type accountTier struct {
	Name      string `json:"name"`
	AuthIndex string `json:"auth_index"`
	Policy    string `json:"service_tier_policy"`
}

func tierAccount(a *auth.Auth) accountTier {
	name := strings.TrimSpace(a.FileName)
	if name == "" {
		name = a.ID
	}
	return accountTier{Name: name, AuthIndex: a.EnsureIndex(), Policy: tierPolicy(a)}
}

func (h *tierHost) register(engine *gin.Engine, base *handlers.BaseAPIHandler, _ *config.Config) {
	h.manager = base.AuthManager
	// 自有路由不经过 SDK 的管理鉴权，不能接受普通推理密钥。
	management := func(c *gin.Context) {
		if credentialHost.bearer == "" || !hmac.Equal([]byte(c.GetHeader("Authorization")), []byte(credentialHost.bearer)) {
			c.AbortWithStatus(http.StatusUnauthorized)
		}
	}
	engine.GET(tierPath, management, func(c *gin.Context) {
		accounts := []accountTier{}
		for _, a := range h.manager.List() {
			if tierEligible(a) {
				accounts = append(accounts, tierAccount(a))
			}
		}
		c.JSON(http.StatusOK, accounts)
	})
	engine.PATCH(tierPath, management, h.update)
}

func (h *tierHost) update(c *gin.Context) {
	var p struct {
		accountTier
		Label *string `json:"label"`
		Note  *string `json:"note"`
	}
	d := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, 256<<10))
	d.DisallowUnknownFields()
	if d.Decode(&p) != nil || d.Decode(new(any)) != io.EOF || p.Name == "" || p.AuthIndex == "" {
		c.Status(http.StatusUnprocessableEntity)
		return
	}
	switch p.Policy {
	case "follow", "standard", "fast", "ultrafast":
	default:
		c.Status(http.StatusUnprocessableEntity)
		return
	}
	fields := map[string]json.RawMessage{}
	for key, value := range map[string]*string{tierKey: &p.Policy, "label": p.Label, "note": p.Note} {
		if value != nil {
			fields[key], _ = json.Marshal(*value)
		}
	}
	patch, err := sdkauth.ParseCredentialFieldPatch(fields)
	if err != nil {
		c.Status(http.StatusUnprocessableEntity)
		return
	}
	matches := func(a *auth.Auth) bool {
		return tierEligible(a) && a.EnsureIndex() == p.AuthIndex && tierAccount(a).Name == p.Name
	}
	for _, a := range h.manager.List() {
		if !matches(a) {
			continue
		}
		// SDK 的普通 Modify 仅记录落盘错误。持有账号变更锁时先用同一存储保存，
		// 成功后才发布到内存，避免只写了一半或重启后丢失策略。
		ctx := c.Request.Context()
		updated, committed, err := h.manager.Modify(auth.WithSkipPersist(ctx), a.ID, a.RegistrationEpoch, func(current *auth.Auth) error {
			if !matches(current) || current.CodexRefreshPatch != nil {
				return errors.New("凭据已改变")
			}
			patch.Apply(current)
			if p.Label != nil {
				current.Label = *p.Label
			}
			path, err := sdkauth.GetTokenStore().Save(ctx, current)
			if err != nil || path == "" || tierPolicy(current) != p.Policy {
				return errors.New("保存凭据失败")
			}
			return nil
		})
		if err != nil || !committed {
			c.Status(http.StatusConflict)
			return
		}
		c.JSON(http.StatusOK, tierAccount(updated))
		return
	}
	c.Status(http.StatusNotFound)
}
