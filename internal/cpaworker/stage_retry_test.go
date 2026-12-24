package cpaworker

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sparrived/auto-model-key-router/internal/updatecheck"
)

func TestPreflightRunsBeforeAnyDownload(t *testing.T) {
	dir := t.TempDir()
	m := New(filepath.Join(dir, "worker"), t.TempDir())
	if err := os.WriteFile(m.binary, []byte("local-worker"), 0700); err != nil {
		t.Fatal(err)
	}
	local, err := m.inspectComponent()
	if err != nil {
		t.Fatal(err)
	}
	m.preflight = func(string) error { return errors.New("模拟磁盘剩余空间不足") }
	var calls atomic.Int32
	rt := discoveryHTTP(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return discoveryReply(200, "payload"), nil
	})
	err = m.apply(t.Context(), "install", local, independentCandidateForBytes(t, "payload"), nil, rt)
	if !errors.Is(err, ErrUpdateDeferred) {
		t.Fatalf("磁盘预检失败应返回 ErrUpdateDeferred，实得: %v", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("磁盘预检必须在下载前完成，不应发起网络请求，实际发起 %d 次", calls.Load())
	}
}

// 真实托管进程全生命周期链路：瞬断重试下载 -> 排空 -> 停旧 -> 原子切换 -> 起新做健康检查 -> 提交 -> 再回滚。
func TestPerformUpdateRetriesCutThenLifecycleAndRollback(t *testing.T) {
	build := fixtureBuilder(t)
	oldBin := build("8.1.36", false)
	nextBin := build("8.1.37", false)

	dir := t.TempDir()
	m, first := setup(t)
	_, second := setup(t)
	_, third := setup(t)
	first.ID, second.ID, third.ID = "first", "second", "third"
	m.binary = filepath.Join(dir, "worker.exe")
	m.stablePeriod = 300 * time.Millisecond
	if err := os.WriteFile(m.binary, []byte(oldBin), 0700); err != nil {
		t.Fatal(err)
	}
	specs := []Spec{first, second, third}
	for _, spec := range specs {
		if err := m.Start(t.Context(), spec); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.Stop(t.Context(), "third"); err != nil {
		t.Fatal(err)
	}
	assertGroup(t, m, fmt.Sprintf("%x", sha256.Sum256([]byte(oldBin))))

	candidate := independentCandidateForBytes(t, nextBin)
	var downloads atomic.Int32
	origTransport := http.DefaultTransport
	http.DefaultTransport = discoveryHTTP(func(r *http.Request) (*http.Response, error) {
		if !strings.HasSuffix(r.URL.Path, "/cpa-worker-v8.1.37/"+componentName("8.1.37")) {
			t.Errorf("意外请求地址: %s", r.URL.Host+r.URL.Path)
			return nil, errors.New("unexpected host")
		}
		n := downloads.Add(1)
		if n == 1 {
			prefix := len(nextBin) / 4
			return &http.Response{
				StatusCode: 200, Header: http.Header{"Content-Length": []string{fmt.Sprint(len(nextBin))}},
				Body: &cutBodyReader{data: []byte(nextBin[:prefix]), err: io.ErrUnexpectedEOF},
			}, nil
		}
		return discoveryReply(200, nextBin), nil
	})
	t.Cleanup(func() { http.DefaultTransport = origTransport })

	var drains, releases atomic.Int32
	drain := func(context.Context) (func(), error) {
		drains.Add(1)
		return func() { releases.Add(1) }, nil
	}

	if err := m.PerformUpdate(t.Context(), "install", candidate, drain); err != nil {
		t.Fatalf("PerformUpdate 升级链路失败: %v", err)
	}
	if downloads.Load() != 2 || drains.Load() != 1 || releases.Load() != 1 {
		t.Fatalf("链路计数异常: downloads=%d drains=%d releases=%d", downloads.Load(), drains.Load(), releases.Load())
	}
	cur, err := m.CurrentCandidate()
	if err != nil || cur.SDKVersion != "8.1.37" {
		t.Fatalf("升级后当前候选应为 SDK 8.1.37: %+v %v", cur, err)
	}
	assertGroup(t, m, candidate.Digest)
	if m.Status("third").State != "stopped" {
		t.Fatal("原本停止的实例不应被启动")
	}
	manifest, err := m.inspectComponent()
	if err != nil || len(manifest.History) == 0 || manifest.Previous.Digest != curRollbackDigest(t, oldBin) {
		t.Fatalf("提交后回滚历史未记录旧版: %+v %v", manifest, err)
	}

	// 手动回滚：从本地硬链接备份恢复旧二进制并恢复原运行集合。
	if err := m.PerformUpdate(t.Context(), "rollback", Candidate{Digest: manifest.Previous.Digest}, drain); err != nil {
		t.Fatalf("PerformUpdate 回滚链路失败: %v", err)
	}
	back, err := m.CurrentCandidate()
	if err != nil || back.SDKVersion != "8.1.36" {
		t.Fatalf("回滚后应为 SDK 8.1.36: %+v %v", back, err)
	}
	assertGroup(t, m, fmt.Sprintf("%x", sha256.Sum256([]byte(oldBin))))
	if downloads.Load() != 2 {
		t.Fatalf("回滚必须只使用本地备份，不应重新下载: downloads=%d", downloads.Load())
	}
	assertNoStageJunk(t, dir)
}

func curRollbackDigest(t *testing.T, data string) string {
	t.Helper()
	return fmt.Sprintf("%x", sha256.Sum256([]byte(data)))
}

type cutBodyReader struct {
	data []byte
	pos  int
	err  error
}

func (r *cutBodyReader) Read(p []byte) (int, error) {
	if r.pos >= len(r.data) {
		return 0, r.err
	}
	n := copy(p, r.data[r.pos:])
	r.pos += n
	return n, nil
}

func (r *cutBodyReader) Close() error { return nil }

func independentCandidateForBytes(t *testing.T, b string) Candidate {
	t.Helper()
	v := "8.1.37"
	sum := sha256.Sum256([]byte(b))
	d := fmt.Sprintf("%x", sum)
	return Candidate{
		Source: SourceIndependent, Tag: "cpa-worker-v" + v, Asset: componentName(v),
		AssetVersion: v, SDKVersion: v, Protocol: 1, OS: runtime.GOOS, Arch: runtime.GOARCH,
		Version: v, Digest: d,
	}
}

func assertNoStageJunk(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".amkr-cpa-worker-") || e.Name() == ".worker-state-" {
			t.Fatalf("残留暂存/状态临时文件: %s", e.Name())
		}
	}
}

// 核心链路：CDN 首包后断流属于纯下载阶段失败，可安全重试；重试成功后才允许进入切换与自检。
func TestStageRetriesTransientBodyCutAndCompletesChain(t *testing.T) {
	build := fixtureBuilder(t)
	nextBin := build("8.1.37", false)
	curBin := build("8.1.36", false)
	dir := t.TempDir()
	m := New(filepath.Join(dir, "worker.exe"), filepath.Join(t.TempDir(), "instances"))
	m.stablePeriod = 40 * time.Millisecond
	t.Cleanup(func() { _ = m.Close() })
	if err := os.WriteFile(m.binary, []byte(curBin), 0700); err != nil {
		t.Fatal(err)
	}
	candidate := independentCandidateForBytes(t, nextBin)
	local, err := m.inspectComponent()
	if err != nil {
		t.Fatal(err)
	}

	var attempts atomic.Int32
	rt := discoveryHTTP(func(r *http.Request) (*http.Response, error) {
		n := attempts.Add(1)
		if n == 1 {
			// 模拟日本机 16:06 的现象：拿到 200 响应后，正文刚开始读取就连接中断。
			prefix := len(nextBin) / 3
			return &http.Response{
				StatusCode: 200, Header: http.Header{"Content-Length": []string{fmt.Sprint(len(nextBin))}},
				Body: &cutBodyReader{data: []byte(nextBin[:prefix]), err: io.ErrUnexpectedEOF},
			}, nil
		}
		return discoveryReply(200, nextBin), nil
	})

	if err := m.apply(t.Context(), "install", local, candidate, nil, rt); err != nil {
		t.Fatalf("瞬断重试后完整安装链路应成功，实得: %v", err)
	}
	if got := attempts.Load(); got != 2 {
		t.Fatalf("应在第一次瞬断后重试并只成功一次，请求次数=%d，期望 2", got)
	}
	if d, err := localDigest(m.binary); err != nil || d != candidate.Digest {
		t.Fatalf("切换后二进制摘要不匹配: %s %v", d, err)
	}
	manifest, err := m.inspectComponent()
	if err != nil || manifest.Current.SDKVersion != "8.1.37" {
		t.Fatalf("提交后清单应记录 SDK 8.1.37: %+v %v", manifest.Current, err)
	}
	if _, err := os.Lstat(m.journalPath()); !os.IsNotExist(err) {
		t.Fatal("成功后事务日志未清理")
	}
	assertNoStageJunk(t, dir)
}

func TestStageErrorClassificationAndNoBlindRetry(t *testing.T) {
	dir := t.TempDir()
	m := New(filepath.Join(dir, "worker"), t.TempDir())
	curBytes := []byte("local-worker-binary")
	if err := os.WriteFile(m.binary, curBytes, 0700); err != nil {
		t.Fatal(err)
	}
	local, err := m.inspectComponent()
	if err != nil {
		t.Fatal(err)
	}
	v := independentCandidateForBytes(t, strings.Repeat("x", 4096))

	t.Run("HTTP403不重试且包含状态码", func(t *testing.T) {
		var calls atomic.Int32
		rt := discoveryHTTP(func(*http.Request) (*http.Response, error) {
			calls.Add(1)
			return discoveryReply(403, `{"message":"Forbidden"}`), nil
		})
		err := m.apply(t.Context(), "install", local, v, nil, rt)
		if err == nil || !strings.Contains(err.Error(), "403") {
			t.Fatalf("错误说明必须带具体 HTTP 状态码 403，实得: %v", err)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("403 不可盲目重试下载，调用次数=%d", got)
		}
	})

	t.Run("HTTP502下载重试耗尽后停止且不写事务", func(t *testing.T) {
		var calls atomic.Int32
		rt := discoveryHTTP(func(*http.Request) (*http.Response, error) {
			calls.Add(1)
			return discoveryReply(502, "Bad Gateway"), nil
		})
		err := m.apply(t.Context(), "install", local, v, nil, rt)
		if err == nil || !strings.Contains(err.Error(), "502") {
			t.Fatalf("502 错误必须带状态码，实得: %v", err)
		}
		if got := calls.Load(); got != 3 {
			t.Fatalf("502 属可重试瞬断，期望最多尝试 3 次，实得 %d 次", got)
		}
		if d, _ := localDigest(m.binary); d != local.Current.Digest {
			t.Fatal("下载失败不应改变本地二进制")
		}
		if _, serr := os.Lstat(m.journalPath()); !os.IsNotExist(serr) {
			t.Fatal("下载失败不应产生事务日志")
		}
		assertNoStageJunk(t, dir)
	})

	t.Run("摘要冲突不重试", func(t *testing.T) {
		var calls atomic.Int32
		rt := discoveryHTTP(func(*http.Request) (*http.Response, error) {
			calls.Add(1)
			return discoveryReply(200, "different-payload"), nil
		})
		err := m.apply(t.Context(), "install", local, v, nil, rt)
		if !errors.Is(err, ErrReleaseConflict) {
			t.Fatalf("摘要冲突应返回 ErrReleaseConflict，实得: %v", err)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("摘要冲突绝不能重下重试，调用次数=%d", got)
		}
	})

	t.Run("调用方取消上下文不重试", func(t *testing.T) {
		var calls atomic.Int32
		ctx, cancel := context.WithCancel(t.Context())
		rt := discoveryHTTP(func(*http.Request) (*http.Response, error) {
			if calls.Add(1) == 2 {
				cancel()
			}
			return nil, context.Canceled
		})
		_ = rt
		err := m.apply(ctx, "install", local, v, nil, rt)
		if err == nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("取消应返回 context.Canceled: %v", err)
		}
		if got := calls.Load(); got > 1 {
			t.Fatalf("已取消的任务不得继续重试下载，调用次数=%d", got)
		}
	})
}

func TestFetchComponentPreservesCauseWithoutLeakingSignedQuery(t *testing.T) {
	rt := discoveryHTTP(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Host {
		case "github.com":
			resp := discoveryReply(302, "")
			resp.Header.Set("Location", "https://release-assets.githubusercontent.com/object?sig=TopSecretSig999&token=abc")
			return resp, nil
		default:
			return nil, &url.Error{Op: "dial", URL: r.URL.String(), Err: errors.New("connection reset by peer")}
		}
	})
	_, err := FetchComponent(t.Context(), rt, updatecheck.GitHubReleasesURL+"/download/cpa-worker-v8.1.37/"+componentName("8.1.37"), 10*time.Second)
	if err == nil {
		t.Fatal("网络失败应返回错误")
	}
	msg := err.Error()
	if !strings.Contains(msg, "connection reset") {
		t.Fatalf("错误必须保留底层原因（连接被重置），实得: %s", msg)
	}
	if strings.Contains(msg, "TopSecretSig999") || strings.Contains(msg, "token=abc") {
		t.Fatalf("错误文本泄露了签名 URL query: %s", msg)
	}

	// http.Client.Timeout 触发的超时必须保留 DeadlineExceeded 以供上层区分瞬断。
	slowRT := discoveryHTTP(func(*http.Request) (*http.Response, error) {
		return nil, &url.Error{Op: "Get", URL: "https://release-assets.githubusercontent.com/x?sig=HiddenSig", Err: context.DeadlineExceeded}
	})
	_, err = FetchComponent(t.Context(), slowRT, updatecheck.GitHubReleasesURL+"/download/cpa-worker-v8.1.37/"+componentName("8.1.37"), 10*time.Second)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("http.Client 超时错误必须保留 context.DeadlineExceeded 以便上层识别瞬断: %v", err)
	}
	if strings.Contains(err.Error(), "HiddenSig") {
		t.Fatalf("超时错误泄露了签名 query: %s", err.Error())
	}
}
