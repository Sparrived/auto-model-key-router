package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	if os.Getenv("AMKR_TEST_CPA_CHILD") == "1" {
		if url := os.Getenv("AMKR_TEST_CODEX_UPSTREAM"); url != "" {
			useLoopbackStore(url)
		}
		main()
		return
	}
	os.Exit(m.Run())
}

func TestRejectInvalidStartup(t *testing.T) {
	k := strings.Repeat("k", 32)
	for _, raw := range []string{
		`{}`,
		fmt.Sprintf(`{"version":1,"port":8317,"management_key":%q,"api_key":%q}`, k, k),
		fmt.Sprintf(`{"version":2,"port":8317,"management_key":%q,"api_key":%q}`, k, k+"a"),
		fmt.Sprintf(`{"version":1,"port":8317,"management_key":%q,"api_key":%q,"host":"0.0.0.0"}`, k, k+"a"),
	} {
		if _, err := readStartup(bufio.NewReader(strings.NewReader(raw + "\n"))); err == nil {
			t.Fatal("错误接受非法启动参数")
		}
	}
}

// 测试子进程调用实际入口，独立工作目录、动态回环端口、无用户配置或上游凭据。
func TestLoopbackAndParentEOF(t *testing.T) {
	startLoopback(t, "", map[string]string{"local.json": `{"type":"claude","email":"test@example.invalid"}`}, nil)
}

func startLoopback(t *testing.T, upstream string, credentials map[string]string, checkUsage func([]usageEvent)) (startup, string, string) {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().(*net.TCPAddr)
	ln.Close()
	p := startup{Proof: strings.Repeat("p", 32), Version: 1, Port: addr.Port, ManagementKey: strings.Repeat("m", 32), APIKey: strings.Repeat("a", 32)}
	// t.Context 在 Cleanup 前已取消，子进程应先通过 stdin EOF 正常退出。
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, os.Args[0])
	cmd.Dir = t.TempDir()
	if err := os.Mkdir(filepath.Join(cmd.Dir, "auth"), 0700); err != nil {
		t.Fatal(err)
	}
	for name, data := range credentials {
		if err := os.WriteFile(filepath.Join(cmd.Dir, "auth", name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	cmd.Env = append(os.Environ(), "AMKR_TEST_CPA_CHILD=1", "AMKR_TEST_CODEX_UPSTREAM="+upstream, "MANAGEMENT_PASSWORD=ignored", "HTTPS_PROXY=http://127.0.0.1:1", "HTTP_PROXY=http://127.0.0.1:1", "NO_PROXY=localhost,127.0.0.1")
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	pipe, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pipe.Close()
		if err := cmd.Wait(); err != nil {
			t.Errorf("工作进程未正常退出: %v", err)
		}
		if strings.Contains(output.String(), p.APIKey) || strings.Contains(output.String(), p.ManagementKey) {
			t.Error("不应输出密钥")
		}
		// 等进程退出后再读缓冲区，确保 SDK 异步用量回调已排空。
		if checkUsage != nil && !t.Failed() {
			var events []usageEvent
			for line := range strings.Lines(output.String()) {
				data, ok := strings.CutPrefix(line, "AMKR_USAGE "+p.Proof+" ")
				var frame usageFrame
				if ok && json.Unmarshal([]byte(data), &frame) == nil && frame.Event != nil {
					events = append(events, *frame.Event)
				}
			}
			checkUsage(events)
		}
	})
	if err := json.NewEncoder(pipe).Encode(p); err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Timeout: 2 * time.Second}
	defer client.CloseIdleConnections()
	check := func(method, path, key string) int {
		req, err := http.NewRequestWithContext(ctx, method, "http://"+addr.String()+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+key)
		resp, err := client.Do(req)
		if err != nil {
			return 0
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	deadline := time.Now().Add(8 * time.Second)
	for check("GET", "/v1/models", p.APIKey) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("本机服务未就绪")
		}
		time.Sleep(50 * time.Millisecond)
	}
	for _, c := range []struct {
		method, path, key string
		want              int
	}{
		{"GET", "/v1/models", p.APIKey, 200},
		{"GET", "/v1/models", p.ManagementKey, 401},
		{"GET", "/v8/management/credentials", p.ManagementKey, 200},
		{"GET", tierPath, p.APIKey, 401},
		{"PATCH", tierPath, p.APIKey, 401},
		{"GET", "/v8/management/config", p.ManagementKey, 200},
		{"GET", "/v8/management/observability/usage/queue", p.ManagementKey, 403},
		{"GET", "/v8/management/credentials", "ignored", 401},
		{"PATCH", "/v8/management/config", p.ManagementKey, 403},
		{"POST", "/v8/management/plugins/store/x/install", p.ManagementKey, 403},
	} {
		if got := check(c.method, c.path, c.key); got != c.want {
			t.Errorf("%s %s: %d, want %d", c.method, c.path, got, c.want)
		}
	}
	// SDK 先监听端口再在后台协程注册模型，期间 /v1/models 会返回 200 空列表；
	// 这里必须轮询到非空而不是只查一次，否则状态码检查跑得快时会撞上未注册完的窗口。
	modelDeadline := time.Now().Add(5 * time.Second)
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr.String()+"/v1/models", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+p.APIKey)
		resp, err := client.Do(req)
		if err != nil {
			if time.Now().After(modelDeadline) {
				t.Fatalf("查询模型列表超时: %v", err)
			}
			time.Sleep(50 * time.Millisecond)
			continue
		}
		var list struct {
			Data []json.RawMessage `json:"data"`
		}
		decodeErr := json.NewDecoder(resp.Body).Decode(&list)
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK && decodeErr == nil && len(list.Data) > 0 {
			break
		}
		if time.Now().After(modelDeadline) {
			t.Fatalf("本地模拟账号的模型未注册: status=%d decodeErr=%v count=%d", resp.StatusCode, decodeErr, len(list.Data))
		}
		time.Sleep(50 * time.Millisecond)
	}
	data, err := os.ReadFile(filepath.Join(cmd.Dir, "config.yaml"))
	if err != nil || bytes.Contains(data, []byte(p.ManagementKey)) {
		t.Error("未安全生成配置")
	}
	return p, "http://" + addr.String(), cmd.Dir
}
