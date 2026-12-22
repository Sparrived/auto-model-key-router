package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

// 只在启动时写入。本中间件在 SDK 的管理鉴权之前运行；特别是 SDK 回调原本无需鉴权。
var credentialHost struct{ bearer, base string }

func configureCredentials(p startup) {
	credentialHost.bearer = "Bearer " + p.ManagementKey
	credentialHost.base = "http://127.0.0.1:" + strconv.Itoa(p.Port) + "/v8/management"
}

var credentialName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.@+-]{0,174}\.json$`)
var credentialDevice = regexp.MustCompile(`(?i)^(con|prn|aux|nul|com[1-9]|lpt[1-9])\.`)

func safeCredentialName(name string) bool {
	return credentialName.MatchString(name) && !strings.Contains(name, "..") && !credentialDevice.MatchString(name)
}

// SDK 的 auth_index 可能由凭据路径派生。删除前记下文件名摘要，禁止从管理页
// 再用同名导入另一账户，否则旧用量和旧删除确认可能指向新身份。
func retiredName(name string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(name)))
	return ".retired-" + hex.EncodeToString(sum[:])
}

// 只识别内置 Claude/Codex 的标准字段；不透传任意 metadata、代理、地址、请求头和插件指令。
func cleanCredential(raw []byte) ([]byte, error) {
	bad := errors.New("不支持的凭据格式")
	var data map[string]any
	if json.Unmarshal(raw, &data) != nil || (data["type"] != "codex" && data["type"] != "claude") {
		return nil, bad
	}
	for k, v := range data {
		switch k {
		case "type", "access_token", "refresh_token", "id_token", "last_refresh", "email", "expired", "account_id", "plan_type", "account_uuid", "organization_uuid", "organization_name", "organization_type", "rate_limit_tier":
			if text, ok := v.(string); !ok || strings.ContainsAny(text, "\x00\r\n") {
				return nil, bad
			}
		case "disabled":
			if _, ok := v.(bool); !ok {
				return nil, bad
			}
		case "claude_device_ids":
			ids, ok := v.([]any)
			if !ok {
				return nil, bad
			}
			for _, id := range ids {
				if text, ok := id.(string); !ok || strings.ContainsAny(text, "\x00\r\n") {
					return nil, bad
				}
			}
		default:
			return nil, bad
		}
	}
	if token, _ := data["access_token"].(string); strings.TrimSpace(token) == "" {
		return nil, bad
	}
	return json.Marshal(data)
}

// SDK 上传默认覆盖同名文件；托管模式只准独占新建，重启后由 SDK 加载。
func importCredential(name string, raw []byte) int {
	if !safeCredentialName(name) {
		return 422
	}
	clean, err := cleanCredential(raw)
	if err != nil {
		return 422
	}
	if info, err := os.Lstat("auth"); err != nil || !info.IsDir() {
		return 409
	}
	path := filepath.Join("auth", name)
	if _, err := os.Lstat(retiredName(name)); !errors.Is(err, os.ErrNotExist) {
		return 409
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if errors.Is(err, os.ErrExist) {
		return 409
	}
	if err != nil {
		return 500
	}
	_, err = f.Write(clean)
	closeErr := f.Close()
	if err != nil || closeErr != nil {
		_ = os.Remove(path)
		return 500
	}
	return 200
}

func credentialRoute(c *gin.Context) bool {
	path := c.FullPath()
	if path == "/anthropic/callback" || path == "/codex/callback" {
		c.AbortWithStatus(403)
		return true
	}
	action := c.Request.Method + " " + path
	switch action {
	case "POST /v8/management/credentials", "DELETE /v8/management/credentials", "GET /v8/management/oauth/auth-url", "GET /v8/management/oauth/status", "POST /v8/management/oauth/callback":
	default:
		return false
	}
	if credentialHost.bearer == "" || !hmac.Equal([]byte(c.GetHeader("Authorization")), []byte(credentialHost.bearer)) {
		c.AbortWithStatus(401)
		return true
	}
	q := c.Request.URL.Query()
	switch action {
	case "POST /v8/management/credentials", "DELETE /v8/management/credentials":
		name := q.Get("name")
		if len(q) != 1 || len(q["name"]) != 1 || !safeCredentialName(name) {
			c.AbortWithStatus(422)
			return true
		}
		if c.Request.Method == "POST" {
			raw, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, 256<<10))
			if err != nil {
				c.AbortWithStatus(413)
				return true
			}
			if code := importCredential(name, raw); code != 200 {
				c.AbortWithStatus(code)
				return true
			}
			c.AbortWithStatusJSON(200, gin.H{"status": "ok"})
		} else {
			f, err := os.OpenFile(retiredName(name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
			if err != nil && !errors.Is(err, os.ErrExist) {
				c.AbortWithStatus(409)
				return true
			}
			if f != nil {
				f.Close()
			}
		}
	case "GET /v8/management/oauth/auth-url":
		provider := q.Get("provider")
		if len(q) != 1 || len(q["provider"]) != 1 || (provider != "claude" && provider != "codex") || c.Request.ContentLength != 0 {
			c.AbortWithStatus(422)
			return true
		}
		startBrowserOAuth(c, provider)
	}
	return true
}

type loginWriter struct {
	gin.ResponseWriter
	body bytes.Buffer
}

func (w *loginWriter) Write(b []byte) (int, error) { w.body.Write(b); return w.ResponseWriter.Write(b) }

// SDK is_webui 会监听所有网卡。这里只在固定的回环端口接收一次与当前 state 一致的回调。
func startBrowserOAuth(c *gin.Context, provider string) {
	port, path := "1455", "/auth/callback"
	if provider == "claude" {
		port, path = "54545", "/callback"
	}
	ln, err := net.Listen("tcp4", "127.0.0.1:"+port)
	if err != nil {
		c.AbortWithStatus(409)
		return
	}
	out := &loginWriter{ResponseWriter: c.Writer}
	c.Writer = out
	c.Next()
	var result struct {
		State string `json:"state"`
	}
	if out.Status() != 200 || json.Unmarshal(out.body.Bytes(), &result) != nil || result.State == "" {
		ln.Close()
		return
	}
	srv := &http.Server{ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 8 * time.Second, MaxHeaderBytes: 16 << 10}
	srv.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		q := r.URL.Query()
		if r.Method != "GET" || r.Host != "localhost:"+port || r.URL.Path != path || len(q["state"]) != 1 || q.Get("state") != result.State || len(q["code"]) != 1 || q.Get("code") == "" {
			http.Error(w, "Invalid OAuth callback", 400)
			return
		}
		body, _ := json.Marshal(map[string]string{"provider": provider, "state": result.State, "code": q.Get("code")})
		req, _ := http.NewRequestWithContext(r.Context(), "POST", credentialHost.base+"/oauth/callback", bytes.NewReader(body))
		req.Header.Set("Authorization", credentialHost.bearer)
		req.Header.Set("Content-Type", "application/json")
		client := http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		resp, err := client.Do(req)
		if err != nil {
			http.Error(w, "Callback unavailable", 502)
			return
		}
		resp.Body.Close()
		if resp.StatusCode != 200 {
			http.Error(w, "Callback rejected", 409)
			return
		}
		ln.Close()
		io.WriteString(w, "Callback received. Return to AMKR to check the login result.")
	})
	go func() {
		timer := time.AfterFunc(5*time.Minute, func() { srv.Close() })
		defer timer.Stop()
		_ = srv.Serve(ln)
	}()
}
