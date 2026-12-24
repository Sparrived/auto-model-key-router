package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type serverRoundTrip func(*http.Request) (*http.Response, error)

func (f serverRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func workerReleaseJSON(v string, payloadLen int) string {
	asset := "amkr-cpa-worker_v1_" + v + "_" + runtime.GOOS + "_" + runtime.GOARCH
	if runtime.GOOS == "windows" {
		asset += ".exe"
	}
	d := sha256.Sum256([]byte("candidate-payload-" + v))
	sm := sha256.Sum256([]byte("manifest"))
	sl := sha256.Sum256([]byte("license"))
	return fmt.Sprintf(`[{"tag_name":"cpa-worker-v%[1]s","published_at":"2026-12-24T05:41:40Z","assets":[{"name":%[2]q,"state":"uploaded","size":%[3]d,"digest":"sha256:%[4]x"},{"name":"checksums.txt","state":"uploaded","size":1,"digest":"sha256:%[5]x"},{"name":"CLIProxyAPI-LICENSE.txt","state":"uploaded","size":1,"digest":"sha256:%[6]x"}]}]`,
		v, asset, payloadLen, d, sm, sl)
}

func doWorkerUpdateReq(a *App, method, target, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, target, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer local-key")
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	a.Handler().ServeHTTP(w, r)
	return w
}

// 完整 HTTP API -> autoupdate 控制器 -> installWorker -> cpaworker 下载 -> 状态持久化 -> 日志 链路。
func TestWorkerUpdateAutomationChainSurfacesSpecificError(t *testing.T) {
	var logs lockedBuffer
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	workerName := "amkr-cpa-worker"
	if runtime.GOOS == "windows" {
		workerName += ".exe"
	}
	defaultBin := filepath.Join(filepath.Dir(exe), workerName)

	a := newTestAppWith(t, t.TempDir(), appFixture{
		mutate: func(o *Options) {
			o.Logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
			if _, err := os.Lstat(defaultBin); !os.IsNotExist(err) {
				t.Fatalf("测试目标路径已存在文件，拒绝覆盖: %s", defaultBin)
			}
			if err := os.WriteFile(defaultBin, buildLocalWorkerFixture(t, "8.1.36"), 0700); err != nil {
				t.Fatal(err)
			}
			// 在 App.Close 之后再删除测试二进制（LIFO：本清理先注册、后执行）。
			t.Cleanup(func() { _ = os.Remove(defaultBin) })
		},
	})
	t.Cleanup(func() { _ = a.Close() })

	// 非并行测试内临时替换 DefaultTransport：Discover 与 FetchComponent 在 transport=nil 时都读取它。
	origDefault := http.DefaultTransport
	http.DefaultTransport = serverRoundTrip(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Host {
		case "api.github.com":
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(workerReleaseJSON("8.1.37", 4096)))}, nil
		case "github.com":
			resp := &http.Response{StatusCode: 302, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(""))}
			resp.Header.Set("Location", "https://release-assets.githubusercontent.com/pkg?sig=SuperSecretQueryToken")
			return resp, nil
		default:
			// 模拟 CDN 网关在重定向之后持续返回 502。
			return &http.Response{StatusCode: 502, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("Bad Gateway"))}, nil
		}
	})
	t.Cleanup(func() { http.DefaultTransport = origDefault })

	// 1) 真实 HTTP PUT 策略（自动安装补丁，120 分钟间隔）。
	pol := `{"revision":0,"policy":{"mode":"patch","interval_minutes":120,"window_start":"","window_end":"","timezone":"UTC","defer_until":"","exclusive_worker":true}}`
	if w := doWorkerUpdateReq(a, http.MethodPut, "/api/cpa-worker-updates", pol); w.Code != http.StatusOK {
		t.Fatalf("PUT 策略失败: %d %s", w.Code, w.Body.String())
	}

	// 2) 真实 HTTP POST check -> 轮询 GET 直到发现候选 8.1.37。
	if w := doWorkerUpdateReq(a, http.MethodPost, "/api/cpa-worker-updates/check", ""); w.Code != http.StatusAccepted {
		t.Fatalf("POST check 失败: %d %s", w.Code, w.Body.String())
	}
	var checked map[string]any
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		w := doWorkerUpdateReq(a, http.MethodGet, "/api/cpa-worker-updates", "")
		_ = json.Unmarshal(w.Body.Bytes(), &checked)
		ph, _ := checked["phase"].(string)
		if ph == "available" || ph == "current" || ph == "failed" || ph == "deferred" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	candObj, _ := checked["candidate"].(map[string]any)
	if checked["phase"] != "available" || candObj == nil || candObj["sdk_version"] != "8.1.37" {
		t.Fatalf("HTTP 检查链路未得到候选 8.1.37: %v", checked)
	}

	// 3) 直接调用 installWorker 验证具体失败原因分类与日志脱敏（跨平台覆盖）。
	st := a.updates.Status("worker")
	if st.Candidate == nil {
		t.Fatal("候选未写入状态")
	}
	out := a.installWorker(context.Background(), "install", *st.Candidate)
	if strings.Contains(out.Reason, "下载或维护预检失败") {
		t.Fatalf("失败原因不应仍是笼统的「下载或维护预检失败」猜测文案: %s", out.Reason)
	}
	if !strings.Contains(out.Reason, "502") {
		t.Fatalf("502 失败原因必须明确指出 HTTP 502，实得: %s", out.Reason)
	}
	if strings.Contains(out.Reason, "SuperSecretQueryToken") {
		t.Fatalf("面板原因泄露了签名 URL query: %s", out.Reason)
	}
	// 持续瞬断（多次尝试均失败）应安全延后到下一常规检查周期，而不是触发 4 小时失败退避与红色故障状态。
	if out.Phase != "deferred" {
		t.Fatalf("纯下载阶段持续瞬断应返回 deferred 以便正常周期重试，实得 phase=%s reason=%s", out.Phase, out.Reason)
	}
	logText := logs.String()
	if !strings.Contains(logText, "502") {
		t.Fatalf("服务端日志必须记录具体失败原因（含 502），实得日志片段: %s", tailString(logText, 1500))
	}
	if strings.Contains(logText, "SuperSecretQueryToken") {
		t.Fatal("服务端日志泄露了签名 URL query")
	}

	// 4) Linux 下通过真实 HTTP POST install -> Controller -> 状态机 -> 落盘 JSON -> GET JSON 全链路。
	if runtime.GOOS != "linux" {
		return
	}
	// 4a) 持续 502：多次下载瞬断耗尽后应记录 deferred（Failures 保持 0、NextCheck 不加倍），API 与落盘均可见 502 具体原因。
	http.DefaultTransport = serverRoundTrip(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Host {
		case "api.github.com":
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(workerReleaseJSON("8.1.37", 4096)))}, nil
		default:
			return &http.Response{StatusCode: 502, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("Bad Gateway"))}, nil
		}
	})
	if w := doWorkerUpdateReq(a, http.MethodPost, "/api/cpa-worker-updates/install", ""); w.Code != http.StatusAccepted {
		t.Fatalf("POST install 未受理: %d %s", w.Code, w.Body.String())
	}
	deadline = time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		st := a.updates.Status("worker")
		if (st.Phase == "deferred" || st.Phase == "failed") && st.Reason != "权限或运行条件已变化" && strings.Contains(st.Reason, "502") {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	stAfter502 := a.updates.Status("worker")
	if stAfter502.Phase != "deferred" || !strings.Contains(stAfter502.Reason, "502") {
		t.Fatalf("持续 502 经控制器应记录带 502 原因的 deferred，实得 phase=%s reason=%s", stAfter502.Phase, stAfter502.Reason)
	}
	if stAfter502.NextCheck == "" {
		t.Fatalf("NextCheck 不应为空: %+v", stAfter502)
	}
	// Failures 未因下载瞬断递增 -> 下次检查仍是常规 120 分钟间隔（不会翻成 240 分钟）。
	lastCheckTime, e1 := time.Parse(time.RFC3339, stAfter502.LastCheck)
	nextCheckTime, e2 := time.Parse(time.RFC3339, stAfter502.NextCheck)
	if e1 != nil || e2 != nil || nextCheckTime.Sub(lastCheckTime) > 121*time.Minute {
		t.Fatalf("下载瞬断不应触发失败翻倍退避: lastCheck=%s next=%s", stAfter502.LastCheck, stAfter502.NextCheck)
	}

	// 4b) 同候选下改为 HTTP 403（非瞬断）-> 记录 failed 与 HTTP 403，且不打隔离标记。
	http.DefaultTransport = serverRoundTrip(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Host {
		case "api.github.com":
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(workerReleaseJSON("8.1.37", 4096)))}, nil
		default:
			return &http.Response{StatusCode: 403, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("Forbidden"))}, nil
		}
	})
	if w := doWorkerUpdateReq(a, http.MethodPost, "/api/cpa-worker-updates/install", ""); w.Code != http.StatusAccepted {
		t.Fatalf("第二次 POST install 未受理: %d %s", w.Code, w.Body.String())
	}
	deadline = time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		st := a.updates.Status("worker")
		if st.Phase == "failed" && strings.Contains(st.Reason, "403") {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	stFinal := a.updates.Status("worker")
	if stFinal.Phase != "failed" || !strings.Contains(stFinal.Reason, "403") || stFinal.Quarantined != "" {
		t.Fatalf("403 应记录 failed 且不隔离候选，实得 phase=%s reason=%s quarantined=%s", stFinal.Phase, stFinal.Reason, stFinal.Quarantined)
	}
	wGet := doWorkerUpdateReq(a, http.MethodGet, "/api/cpa-worker-updates", "")
	if wGet.Code != http.StatusOK || !strings.Contains(wGet.Body.String(), "403") {
		t.Fatalf("GET 状态接口未返回具体 403 原因: %d %s", wGet.Code, wGet.Body.String())
	}
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(a.configPath), ".amkr-updates", "worker.json"))
	if err != nil || !bytes.Contains(raw, []byte("403")) {
		t.Fatalf("落盘状态文件未记录具体 403 原因: %v %s", err, raw)
	}
}

func tailString(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}

// 构造带合法 buildinfo（worker/cpa 模块 + CLIProxyAPI SDK 依赖版本）的最小本地 Worker 文件，无需真实 SDK 代码。
func buildLocalWorkerFixture(t *testing.T, sdkVersion string) []byte {
	t.Helper()
	dir := t.TempDir()
	write := func(rel, content string) {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil || os.WriteFile(p, []byte(content), 0600) != nil {
			t.Fatal(rel)
		}
	}
	write("main.go", `package main
import _ "github.com/router-for-me/CLIProxyAPI/v8"
func main() {}`)
	write("go.mod", "module github.com/Sparrived/auto-model-key-router/worker/cpa\n\ngo 1.24.2\nrequire github.com/router-for-me/CLIProxyAPI/v8 v"+sdkVersion+"\n")
	write("vendor/modules.txt", "# github.com/router-for-me/CLIProxyAPI/v8 v"+sdkVersion+"\n## explicit; go 1.24.2\ngithub.com/router-for-me/CLIProxyAPI/v8\n")
	write("vendor/github.com/router-for-me/CLIProxyAPI/v8/mock.go", "package CLIProxyAPI\nconst V = 1\n")
	cmd := exec.Command("go", "build", "-buildvcs=false", "-mod=vendor", "-o", "worker.exe", ".")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOPROXY=off", "GOWORK=off", "GOTOOLCHAIN=local", "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("编译本地测试 Worker 失败: %v %s", err, out)
	}
	b, err := os.ReadFile(filepath.Join(dir, "worker.exe"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}
