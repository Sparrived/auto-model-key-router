package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"time"

	"github.com/Sparrived/auto-model-key-router/internal/canonical"
)

type credentialAction struct {
	Provider   string          `json:"provider"`
	State      string          `json:"state"`
	URL        string          `json:"url"`
	Name       string          `json:"name"`
	AuthIndex  string          `json:"auth_index"`
	Credential json.RawMessage `json:"credential"`
}

var oauthStatePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{16,128}$`)
var credentialFilePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.@+-]{0,174}\.json$`)

func (s *Server) runningWorkerClient(r *http.Request) (cpaManagementClient, error) {
	spec, err := s.runningWorker(r)
	if err != nil {
		return cpaManagementClient{}, err
	}
	return cpaManagementClient{baseURL: "http://127.0.0.1:" + strconv.Itoa(spec.Port), http: s.Workers.Client(spec.ID, 10*time.Second), key: spec.ManagementKey}, nil
}

// 不能向外部实例、代理或跟随 30x 递交凭据。OAuth 授权地址仅返回给用户浏览器。
func (s *Server) registerWorkerCredentials(mux *http.ServeMux) []string {
	var patterns []string
	for _, action := range []string{"login", "status", "callback", "import", "delete"} {
		pattern := "POST /api/cpa-instances/{instance_id}/credentials/" + action
		patterns = append(patterns, pattern)
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			s.run(w, http.StatusOK, func() (*canonical.Value, error) {
				client, err := s.runningWorkerClient(r)
				if err != nil {
					return nil, err
				}
				var payload credentialAction
				d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10))
				d.DisallowUnknownFields()
				if d.Decode(&payload) != nil || d.Decode(new(any)) != io.EOF {
					return nil, httpErrorf(422, "凭据参数无效或超过 256 KiB")
				}
				return runCredentialAction(r.Context(), client, action, payload)
			})
		})
	}
	return patterns
}

func oauthAddresses(provider string) (string, string) {
	switch provider {
	case "codex":
		return "https://auth.openai.com/oauth/authorize", "http://localhost:1455/auth/callback"
	case "claude":
		return "https://claude.ai/oauth/authorize", "http://localhost:54545/callback"
	default:
		return "", ""
	}
}

func oauthQuery(raw, expected, state string) (url.Values, bool) {
	u, err := url.Parse(raw)
	if err != nil || expected == "" || u.Fragment != "" || u.User != nil || !oauthStatePattern.MatchString(state) {
		return nil, false
	}
	q, err := url.ParseQuery(u.RawQuery)
	u.RawQuery = ""
	return q, err == nil && u.String() == expected && len(q["state"]) == 1 && q.Get("state") == state
}

func runCredentialAction(ctx context.Context, c cpaManagementClient, action string, p credentialAction) (*canonical.Value, error) {
	const base = "/v8/management/"
	auth, callback := oauthAddresses(p.Provider)
	bad := httpErrorf(422, "凭据、授权状态或本机回调地址无效")
	failed := httpErrorf(502, "托管 Worker 操作失败，请检查实例状态后重试")
	var result struct {
		Status string `json:"status"`
		URL    string `json:"url"`
		State  string `json:"state"`
	}
	switch action {
	case "login":
		if auth == "" {
			return nil, bad
		}
		err := c.do(ctx, "GET", base+"oauth/auth-url?provider="+p.Provider, nil, &result)
		var upstream *cpaManagementError
		if errors.As(err, &upstream) && upstream.status == 409 {
			return nil, httpErrorf(409, "本机授权回调端口已占用，请结束其他登录或稍后重试")
		}
		q, ok := oauthQuery(result.URL, auth, result.State)
		if err != nil || result.Status != "ok" || !ok || len(q["redirect_uri"]) != 1 || q.Get("redirect_uri") != callback {
			return nil, failed
		}
		return canonicalFromAny(map[string]string{"url": result.URL, "state": result.State})
	case "status":
		if !oauthStatePattern.MatchString(p.State) {
			return nil, bad
		}
		if c.do(ctx, "GET", base+"oauth/status?state="+p.State, nil, &result) != nil {
			return nil, failed
		}
		if result.Status != "wait" && result.Status != "ok" {
			result.Status = "error"
		}
		return canonicalFromAny(map[string]any{"status": result.Status, "restart_required": result.Status == "ok"})
	case "callback":
		q, ok := oauthQuery(p.URL, callback, p.State)
		if !ok || len(q["code"]) != 1 || q.Get("code") == "" || q.Has("error") {
			return nil, bad
		}
		body := map[string]string{"provider": p.Provider, "state": p.State, "code": q.Get("code")}
		if c.do(ctx, "POST", base+"oauth/callback", body, &result) != nil || result.Status != "ok" {
			return nil, httpErrorf(409, "授权回调无效、已完成或已过期")
		}
		return canonicalFromAny(map[string]string{"status": "wait"})
	case "import", "delete":
		if !credentialFilePattern.MatchString(p.Name) {
			return nil, bad
		}
		path := base + "credentials?name=" + url.QueryEscape(p.Name)
		if action == "delete" {
			if p.AuthIndex == "" {
				return nil, bad
			}
			var page cpaAuthFilesPage
			if c.do(ctx, "GET", base+"credentials", nil, &page) != nil {
				return nil, failed
			}
			matches := 0
			for _, f := range page.Files {
				if f.Name == p.Name || f.AuthIndex == p.AuthIndex {
					if f.Name != p.Name || f.AuthIndex != p.AuthIndex {
						return nil, httpErrorf(409, "凭据身份已变化，请刷新后重试")
					}
					matches++
				}
			}
			if matches != 1 {
				return nil, httpErrorf(409, "无法唯一确认要删除的凭据")
			}
			if c.do(ctx, "DELETE", path, nil, &result) != nil || result.Status != "ok" {
				return nil, failed
			}
		} else {
			if len(p.Credential) == 0 || p.Credential[0] != '{' {
				return nil, bad
			}
			err := c.do(ctx, "POST", path, p.Credential, &result)
			var upstream *cpaManagementError
			if errors.As(err, &upstream) {
				switch upstream.status {
				case 409:
					return nil, httpErrorf(409, "同名凭据已存在或凭据目录不可用")
				case 422:
					return nil, httpErrorf(422, "只允许标准 Claude/Codex 凭据，不支持代理、端点或扩展字段")
				}
			}
			if err != nil || result.Status != "ok" {
				return nil, failed
			}
		}
		return canonicalFromAny(map[string]any{"status": "ok", "restart_required": true})
	default:
		return nil, bad
	}
}
