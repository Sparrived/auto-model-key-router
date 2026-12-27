// amkr-cpa-worker 每个进程仅托管一个实例，避免 CPA 的全局注册表跨实例共享。
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/sirupsen/logrus"
	"golang.org/x/crypto/bcrypt"
)

type startup struct {
	Proof         string `json:"proof_key"`
	Version       int    `json:"version"`
	Port          int    `json:"port"`
	ManagementKey string `json:"management_key"`
	APIKey        string `json:"api_key"`
}

func validKey(s string) bool {
	if len(s) < 32 || len(s) > 64 {
		return false
	}
	for _, c := range s {
		if c < 0x21 || c > 0x7e {
			return false
		}
	}
	return true
}

func readStartup(r *bufio.Reader) (startup, error) {
	var p startup
	line, err := r.ReadSlice('\n')
	d := json.NewDecoder(bytes.NewReader(line))
	d.DisallowUnknownFields()
	if err != nil || d.Decode(&p) != nil || d.Decode(new(any)) != io.EOF || len(p.Proof) < 26 || p.Version != 1 || p.Port < 1 || p.Port > 65535 || !validKey(p.ManagementKey) || !validKey(p.APIKey) || p.ManagementKey == p.APIKey {
		return startup{}, errors.New("启动参数无效")
	}
	return p, nil
}

// 配置由宿主派生，不合并旧文件中的监听、认证或插件选项。管理密码只写入 bcrypt 摘要。
func prepare(dir string, p startup) (*config.Config, string, error) {
	auth := filepath.Join(dir, "auth")
	if err := os.Mkdir(auth, 0700); err != nil && !os.IsExist(err) {
		return nil, "", err
	}
	if info, err := os.Lstat(auth); err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, "", errors.New("凭据目录无效")
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(p.ManagementKey), bcrypt.DefaultCost)
	if err != nil {
		return nil, "", err
	}
	data := []byte(fmt.Sprintf(`config-version: 8
server:
  host: 127.0.0.1
  port: %d
  discovery:
    enabled: false
management:
  allow-remote: false
  secret-key: %q
  disable-control-panel: true
  disable-auto-update-panel: true
access:
  api-keys: [%q]
oauth:
  auth-dir: %q
observability:
  usage:
    usage-statistics-enabled: true
plugins:
  enabled: false
`, p.Port, hash, p.APIKey, auth))
	cfg, err := config.ParseConfigBytes(data)
	if err != nil {
		return nil, "", err
	}
	if cfg.Host != "127.0.0.1" || cfg.Port != p.Port || cfg.AuthDir != auth || cfg.Plugins.Enabled || !cfg.UsageStatisticsEnabled || cfg.RemoteManagement.AllowRemote || !cfg.RemoteManagement.DisableControlPanel || !cfg.RemoteManagement.DisableAutoUpdatePanel || cfg.RemoteManagement.SecretKey != string(hash) || len(cfg.APIKeys) != 1 || cfg.APIKeys[0] != p.APIKey {
		return nil, "", errors.New("配置不符合托管约束")
	}
	path := filepath.Join(dir, "config.yaml")
	tmp, err := os.CreateTemp(dir, ".config-*")
	if err != nil {
		return nil, "", err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(data)
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	return cfg, path, err
}

// 托管配置和插件不能通过 CPA 自身的管理路由改写；其余鉴权仍由 SDK 负责。
func managedRoutes(c *gin.Context) {
	// 档位标记只能由选中凭据后的进程内回调产生。
	c.Request.Header.Del(tierHeader)
	if credentialRoute(c) {
		return
	}
	path := c.FullPath()
	if !strings.HasPrefix(path, "/v0/management") && !strings.HasPrefix(path, "/v8/management") {
		return
	}
	switch c.Request.Method + " " + path {
	case "GET /v8/management/config",
		"GET /v8/management/credentials", "GET /v8/management/credentials/models",
		"PATCH /v8/management/credentials/status", "PATCH /v8/management/credentials/fields",
		"POST /v8/management/requests/api-call", "POST /v8/management/routing/cooldown/reset":
		return
	}
	c.AbortWithStatus(http.StatusForbidden)
}

func run(ctx context.Context, cancel context.CancelFunc) error {
	if len(os.Args) != 1 || os.Unsetenv("MANAGEMENT_PASSWORD") != nil {
		return errors.New("启动环境无效")
	}
	r := bufio.NewReader(os.Stdin)
	p, err := readStartup(r)
	if err != nil {
		return err
	}
	// 宿主持有管道写端。无论主动关闭还是宿主异常结束，读到 EOF 都会取消 Run。
	go func() { _, _ = io.Copy(io.Discard, r); cancel() }()
	dir, err := os.Getwd()
	if err != nil {
		return err
	}
	cfg, path, err := prepare(dir, p)
	if err != nil {
		return err
	}
	if ctx.Err() != nil {
		return nil
	}
	configureCredentials(p)
	proofKey := []byte(p.Proof)
	proof := func(c *gin.Context) {
		if challenge := c.GetHeader("X-AMKR-Challenge"); challenge != "" && len(challenge) <= 128 && c.Request.Method == "GET" && c.FullPath() == "/v8/management/credentials" {
			mac := hmac.New(sha256.New, proofKey)
			mac.Write([]byte(challenge))
			c.Header("X-AMKR-Proof", hex.EncodeToString(mac.Sum(nil)))
			c.AbortWithStatus(204)
		}
	}
	tiers := &tierHost{}
	configureTierRules(cfg)
	service, err := cliproxy.NewBuilder().WithConfig(cfg).WithConfigPath(path).
		WithPluginInterceptorHost(tiers).
		WithServerOptions(api.WithMiddleware(proof, managedRoutes, tiers.observeRequest), api.WithRouterConfigurator(tiers.register)).
		// 禁止 SDK 从磁盘热载未经宿主验证的配置，凭据文件变更在重启时重新读取。
		WithWatcherFactory(func(string, string, func(*config.Config)) (*cliproxy.WatcherWrapper, error) {
			return &cliproxy.WatcherWrapper{}, nil
		}).Build()
	if err != nil {
		return err
	}
	service.RegisterUsagePlugin(tiers)
	stream := startUsage(service, os.Stdout, p.Proof)
	defer stream.close()
	// v8.1.35 的 Run 在返回前 defer Shutdown；不与 SDK 并发执行第二次关闭。
	err = service.Run(ctx)
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

func main() {
	logrus.SetOutput(io.Discard)
	gin.SetMode(gin.ReleaseMode)
	gin.DefaultWriter, gin.DefaultErrorWriter = io.Discard, io.Discard
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	go func() { <-ctx.Done(); time.Sleep(8 * time.Second); os.Exit(1) }()
	if err := run(ctx, cancel); err != nil {
		// 底层错误可能包含原始配置或凭据，不向宿主回显。
		fmt.Fprintln(os.Stderr, "CPA Worker 启动或运行失败")
		os.Exit(1)
	}
}
