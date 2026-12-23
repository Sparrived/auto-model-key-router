package cpaworker

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"
)

// 子进程直接运行当前测试二进制，验证真实 stdin、EOF、回环鉴权和进程回收。
func TestMain(m *testing.M) {
	if len(os.Args) != 1 || os.Getenv("HOME") != os.Getenv("USERPROFILE") || os.Getenv("HOME") == "" {
		os.Exit(m.Run())
	}
	var boot struct {
		Proof   string `json:"proof_key"`
		Version int    `json:"version"`
		Port    int    `json:"port"`
		Key     string `json:"management_key"`
		APIKey  string `json:"api_key"`
	}
	in := bufio.NewReader(os.Stdin)
	line, err := in.ReadBytes('\n')
	if err != nil || json.Unmarshal(line, &boot) != nil || boot.Version != 1 || os.Getenv("MANAGEMENT_PASSWORD") != "" {
		os.Exit(2)
	}
	if filepath.Base(os.Getenv("HOME")) == "selftest" {
		if len(boot.Key) < 32 || len(boot.APIKey) < 32 || boot.Key == boot.APIKey {
			os.Exit(2)
		}
	} else if boot.APIKey != "test-api" || boot.Key != "test-mgmt" {
		os.Exit(2)
	}
	addr := "127.0.0.1:" + strconv.Itoa(boot.Port)
	// 事务测试使用真实子进程：在二进制尾部追加构建标记，只有候选版的第二个实例拒绝就绪。
	if exe, err := os.Executable(); err == nil {
		if f, err := os.Open(exe); err == nil {
			marker := make([]byte, len(badBuild))
			if _, err := f.Seek(-int64(len(marker)), io.SeekEnd); err == nil {
				_, _ = io.ReadFull(f, marker)
			}
			f.Close()
			if string(marker) == badBuild {
				_ = os.WriteFile("candidate-start", nil, 0600)
				if filepath.Base(os.Getenv("HOME")) == "second" {
					os.Exit(10)
				}
			}
		}
	}
	ln, err := net.Listen("tcp4", addr)
	if err != nil {
		os.Exit(3)
	}
	go http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if challenge := r.Header.Get("X-AMKR-Challenge"); challenge != "" && r.Header.Get("Authorization") == "" {
			mac := hmac.New(sha256.New, []byte(boot.Proof))
			mac.Write([]byte(challenge))
			w.Header().Set("X-AMKR-Proof", hex.EncodeToString(mac.Sum(nil)))
			w.WriteHeader(204)
			return
		}
		if r.Method != "GET" || r.URL.Path != "/v8/management/credentials" || r.Header.Get("Authorization") != "Bearer "+boot.Key {
			w.WriteHeader(401)
			return
		}
		switch filepath.Base(os.Getenv("HOME")) {
		case "redirect":
			http.Redirect(w, r, "/other", 302)
		case "exit":
			os.Exit(9)
		default:
			io.WriteString(w, `{"files":[]}`)
		}
	}))
	io.Copy(io.Discard, in)
	if filepath.Base(os.Getenv("HOME")) == "unresponsive" {
		select {}
	}
	if err := os.WriteFile("stopped", nil, 0600); err != nil {
		os.Exit(4)
	}
	os.Exit(0)
}

func setup(t *testing.T) (*Manager, Spec) {
	t.Helper()
	t.Setenv("MANAGEMENT_PASSWORD", "must-not-inherit")
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	m := New(binary, t.TempDir())
	t.Cleanup(func() { m.Close() })
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return m, Spec{ID: "main-1", Port: l.Addr().(*net.TCPAddr).Port, ManagementKey: "test-mgmt", APIKey: "test-api"}
}

func TestWorkerLifecycle(t *testing.T) {
	m, s := setup(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if err := m.Start(ctx, s); err != nil {
		t.Fatal(err)
	}
	cancel()
	if status := m.Status(s.ID); status.State != "running" || status.PID <= 0 {
		t.Fatalf("未就绪: %+v", status)
	}
	if m.Start(t.Context(), s) == nil {
		t.Fatal("重复启动成功")
	}
	var wg sync.WaitGroup
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := m.Stop(t.Context(), s.ID); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if got := m.Status(s.ID); got != (Status{State: "stopped"}) {
		t.Fatalf("停止状态异常: %+v", got)
	}
	if _, err := os.Stat(filepath.Join(m.root, s.ID, "stopped")); err != nil {
		t.Fatal("未收到 EOF 或工作目录不正确", err)
	}
	if err := m.Start(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	if err := m.Close(); err != nil || m.Status(s.ID).State != "stopped" || m.Start(t.Context(), s) == nil {
		t.Fatal("关停失败或关停后仍允许启动")
	}
}

func TestWorkerCrashRecoveryAndManualStop(t *testing.T) {
	m, s := setup(t)
	if err := m.Start(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	if !m.Probe(t.Context(), s.ID) {
		t.Fatal("回环身份探测失败")
	}
	kill := func() {
		m.mu.Lock()
		p := m.instances[s.ID]
		proc := p.process
		m.mu.Unlock()
		if err := proc.Kill(); err != nil {
			t.Fatal(err)
		}
		select {
		case <-p.done:
		case <-time.After(5 * time.Second):
			t.Fatal("子进程未回收")
		}
		if st := m.Status(s.ID); st.State != "restarting" {
			t.Fatalf("未进入恢复等待: %+v", st)
		}
	}
	kill()
	deadline := time.Now().Add(8 * time.Second)
	for m.Status(s.ID).State != "running" && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if !m.Probe(t.Context(), s.ID) || len(m.Events(s.ID)) < 5 {
		t.Fatal("进程未恢复或缺少事件")
	}
	kill()
	if err := m.Stop(t.Context(), s.ID); err != nil || m.Status(s.ID).State != "stopped" {
		t.Fatal("未取消自动重启")
	}
}

func TestUsageStreamIsolation(t *testing.T) {
	var frames []string
	s := usageStream{prefix: []byte("AMKR_USAGE proof "), receive: func(p []byte) { frames = append(frames, string(p)) }}
	s.Write([]byte("untrusted\nAMKR_USAGE wrong secret\nAMKR_USAGE proof "))
	s.Write(make([]byte, 20000))
	s.Write([]byte("\nAMKR_US"))
	s.Write([]byte("AGE proof {}\n"))
	if len(frames) != 1 || frames[0] != "{}" {
		t.Fatal("输出帧未按启动身份隔离")
	}
}

func TestStartRejectsInvalidTargets(t *testing.T) {
	m, s := setup(t)
	for _, id := range []string{"../x", "NUL", "aux", "lpt1", "com2", "a.b", ""} {
		s.ID = id
		if err := m.Start(t.Context(), s); err == nil {
			t.Fatalf("接受非法实例 %q", id)
		}
	}
	s.ID = "main-1"
	l, err := net.Listen("tcp4", "127.0.0.1:"+strconv.Itoa(s.Port))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if m.Start(t.Context(), s) == nil || m.Status(s.ID).State != "failed" {
		t.Fatal("未拒绝端口冲突")
	}
}

func TestInstanceDirRejectsLinks(t *testing.T) {
	root := t.TempDir()
	if err := os.Symlink(t.TempDir(), filepath.Join(root, "linked")); err != nil {
		t.Skipf("系统不允许创建测试符号链接: %v", err)
	}
	if _, err := instanceDir(root, "linked"); err == nil {
		t.Fatal("允许实例目录链接逃逸")
	}
}

func TestShutdownReapsUnresponsiveWorker(t *testing.T) {
	m, s := setup(t)
	s.ID = "unresponsive"
	if err := m.Start(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	if err := m.Stop(ctx, s.ID); err != nil || m.Status(s.ID) != (Status{State: "stopped"}) {
		t.Fatalf("进程未回收: %v, %+v", err, m.Status(s.ID))
	}
}

func TestFailedReadinessReapsWorker(t *testing.T) {
	m, s := setup(t)
	for _, id := range []string{"redirect", "exit"} {
		s.ID = id
		ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
		err := m.Start(ctx, s)
		cancel()
		if status := m.Status(id); err == nil || status.State != "failed" || status.PID != 0 || status.Error == "" {
			t.Fatalf("%s 未失败回收: %+v, %v", id, status, err)
		}
	}
}
