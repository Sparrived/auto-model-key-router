package api

import (
	"net/http"

	"github.com/Sparrived/auto-model-key-router/internal/canonical"
	"github.com/Sparrived/auto-model-key-router/internal/config"
	"github.com/Sparrived/auto-model-key-router/internal/redact"
)

// 预览依赖网关已管理的密钥，必须先校验完整管理权限，再读正文。
// 不走通用参数校验的 input 回显路径，也不把测试样本送到模型或写进配置。
func (s *Server) handleCredentialPreview(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	s.run(w, http.StatusOK, func() (*canonical.Value, error) {
		cfg, err := s.authorizedConfig(r)
		if err != nil {
			return nil, err
		}
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		body, err := requestBody(r)
		if err != nil {
			return nil, httpErrorf(413, "预览请求过大或无法读取")
		}
		data, err := canonical.Parse(body)
		if err != nil || !data.IsObject() || !data.Lookup("text").IsString() || !data.Lookup("credential_redaction").IsObject() {
			return nil, httpErrorf(422, "请提供预览文本和凭据脱敏策略")
		}
		text := data.Lookup("text").Str
		if len(text) > 64<<10 {
			return nil, httpErrorf(413, "预览文本不得超过 64 KiB")
		}
		workspace := data.Lookup("workspace")
		if workspace != nil && !workspace.IsString() {
			return nil, httpErrorf(422, "工作空间必须是字符串")
		}
		policy, err := config.ParseCredentialRedactionConfig(data.Lookup("credential_redaction"))
		if err != nil {
			return nil, httpErrorf(422, "%s", err.Error())
		}
		scanner, err := redact.New(cfg, policy, "preview")
		if err != nil {
			return nil, httpErrorf(503, "凭据检测暂不可用")
		}
		masked := scanner.Text(text)
		if scanner.Err() != nil {
			return nil, httpErrorf(422, "预览匹配数量超出限制")
		}
		counts := canonical.NewObject()
		for name, n := range scanner.Counts() {
			counts.SetKey(name, canonical.NewInt(pyIntLiteral(n)))
		}
		action := policy.ActionFor(config.NormalizeWorkspace(workspace.StringValue()))
		return objectOf(
			canonical.ObjectPair{Key: "text", Value: canonical.NewString(masked)},
			canonical.ObjectPair{Key: "counts", Value: counts},
			canonical.ObjectPair{Key: "action", Value: canonical.NewString(action)},
		), nil
	})
}
