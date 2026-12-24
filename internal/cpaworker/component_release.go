package cpaworker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/Sparrived/auto-model-key-router/internal/updatecheck"
)

const maxWorkerBytes = 256 << 20

// defaultStageBackoff 仅用于纯下载阶段的瞬断重试（尚未触碰本地二进制、备份或事务日志）。
var defaultStageBackoff = []time.Duration{200 * time.Millisecond, 500 * time.Millisecond}

var errRedirectPolicy = errors.New("Worker 下载地址重定向不符合官方安全规则")

// stageError 的 Error() 只返回已脱敏的说明，原始 cause 仅供 errors.Is/As 判断超时、权限等类型。
type stageError struct {
	msg   string
	cause error
	retry bool
}

func (e *stageError) Error() string       { return e.msg }
func (e *stageError) SafeMessage() string { return e.msg }
func (e *stageError) Unwrap() error       { return e.cause }

// IsDownloadTransient 判断错误是否属于尚未产生本地切换副作用的可重试下载失败。
func IsDownloadTransient(err error) bool {
	var se *stageError
	return errors.As(err, &se) && se.retry
}

func (m *Manager) preflightDownload(binary string) error {
	dir := filepath.Dir(binary)
	var err error
	if m.preflight != nil {
		err = m.preflight(dir)
	} else {
		err = preflightSpace(dir, minDownloadFreeBytes(binary))
	}
	if err != nil {
		return fmt.Errorf("%w：%s", ErrUpdateDeferred, updatecheck.SafeErrorText(err, 160))
	}
	return nil
}

func minDownloadFreeBytes(binary string) uint64 {
	size := int64(64 << 20)
	if st, err := os.Stat(binary); err == nil && st.Size() > 0 {
		size = st.Size()
	}
	need := uint64(size) * 4
	if need < 128<<20 {
		need = 128 << 20
	}
	return need
}

func (m *Manager) stageInstallDownload(ctx context.Context, transport http.RoundTripper, candidate componentVersion) (string, error) {
	backoffs := m.stageBackoff
	if backoffs == nil {
		backoffs = defaultStageBackoff
	}
	for attempt := 0; ; attempt++ {
		staged, err := stageComponent(ctx, transport, m.binary, candidate)
		if err == nil {
			return staged, nil
		}
		if attempt >= len(backoffs) || !IsDownloadTransient(err) || ctx.Err() != nil {
			return "", err
		}
		wait := backoffs[attempt]
		if wait <= 0 {
			continue
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", ctx.Err()
		case <-timer.C:
		}
	}
}

var stableVersion = regexp.MustCompile(`^[1-9][0-9]{0,8}\.(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})$`)
var sha256Text = regexp.MustCompile(`^[a-f0-9]{64}$`)

func componentName(version string) string {
	name := "amkr-cpa-worker_v1_" + version + "_" + runtime.GOOS + "_" + runtime.GOARCH
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return name
}

// Candidate 将发布版本和 SDK 依赖分开。旧 manifest 的 version 仅表示资产版本。
type Candidate struct {
	Source       string `json:"source,omitempty"`
	Tag          string `json:"tag,omitempty"`
	Asset        string `json:"asset,omitempty"`
	AssetVersion string `json:"asset_version,omitempty"`
	SDKVersion   string `json:"sdk_version,omitempty"`
	Protocol     int    `json:"protocol,omitempty"`
	OS           string `json:"os,omitempty"`
	Arch         string `json:"arch,omitempty"`
	Version      string `json:"version"`
	Digest       string `json:"sha256"`
}

type componentVersion = Candidate

const (
	SourceIndependent = "independent"
	SourceBundled     = "bundled"
)

type workerRelease struct {
	Tag        string `json:"tag_name"`
	Draft      bool   `json:"draft"`
	Prerelease bool   `json:"prerelease"`
	Published  string `json:"published_at"`
	Assets     []struct {
		Name, Digest, State string
		Size                *int64
	} `json:"assets"`
}

func releaseCandidate(r workerRelease, source string) (Candidate, error) {
	prefix := "v"
	if source == SourceIndependent {
		prefix = "cpa-worker-v"
	}
	version, ok := strings.CutPrefix(r.Tag, prefix)
	if !ok || !stableVersion.MatchString(version) || r.Draft || r.Prerelease {
		return Candidate{}, ErrNoCandidate
	}
	v := Candidate{Source: source, Tag: r.Tag, Asset: componentName(version), AssetVersion: version, Version: version, Protocol: 1, OS: runtime.GOOS, Arch: runtime.GOARCH}
	if source == SourceIndependent {
		v.SDKVersion = version
	}
	sidecars := map[string]bool{}
	for _, a := range r.Assets {
		if source == SourceIndependent && (a.Name == "checksums.txt" || a.Name == "CLIProxyAPI-LICENSE.txt") {
			d, ok := strings.CutPrefix(a.Digest, "sha256:")
			if sidecars[a.Name] || !ok || !sha256Text.MatchString(d) || a.State != "uploaded" || a.Size == nil || *a.Size <= 0 || *a.Size > 2<<20 {
				return Candidate{}, ErrReleaseConflict
			}
			sidecars[a.Name] = true
		}
		if a.Name != v.Asset {
			continue
		}
		digest, ok := strings.CutPrefix(a.Digest, "sha256:")
		if v.Digest != "" || !ok || !sha256Text.MatchString(digest) || (a.Size != nil && (*a.Size <= 0 || *a.Size > maxWorkerBytes)) || (a.State != "" && a.State != "uploaded") {
			return Candidate{}, ErrReleaseConflict
		}
		if source == SourceIndependent && (a.State != "uploaded" || a.Size == nil) {
			return Candidate{}, ErrReleaseConflict
		}
		v.Digest = digest
	}
	if v.Digest == "" {
		return Candidate{}, ErrNoPlatform
	}
	if source == SourceIndependent && len(sidecars) != 2 {
		return Candidate{}, ErrReleaseConflict
	}
	return v, nil
}

func (c Candidate) validRelease() bool {
	if !sha256Text.MatchString(c.Digest) || !stableVersion.MatchString(c.AssetVersion) || c.Version != "" && c.Version != c.AssetVersion || c.Asset != componentName(c.AssetVersion) || c.OS != runtime.GOOS || c.Arch != runtime.GOARCH || c.Protocol != 1 {
		return false
	}
	switch c.Source {
	case SourceIndependent:
		return c.Tag == "cpa-worker-v"+c.AssetVersion && c.SDKVersion == c.AssetVersion && ValidSDK(c.SDKVersion)
	case SourceBundled:
		return c.Tag == "v"+c.AssetVersion && (c.SDKVersion == "" || ValidSDK(c.SDKVersion))
	}
	return false
}

// 不信任响应体附带的下载 URL，也不使用镜像。元数据不允许重定向；资产只允许转到 GitHub 的 HTTPS 分发域。
func componentRedirect(req *http.Request, via []*http.Request) error {
	if len(via) == 0 || len(via) > 3 || via[0].URL.Host != "github.com" || req.URL.Scheme != "https" || req.URL.User != nil {
		return fmt.Errorf("拒绝组件重定向: %w", errRedirectPolicy)
	}
	switch req.URL.Host {
	case "release-assets.githubusercontent.com", "objects.githubusercontent.com":
		return nil
	}
	return fmt.Errorf("拒绝非官方组件地址: %w", errRedirectPolicy)
}

// FetchComponent 只接受固定仓库的 latest API 以及稳定版发布资产。调用方负责限制读取大小并关闭响应体。
func FetchComponent(ctx context.Context, transport http.RoundTripper, address string, timeout time.Duration) (io.ReadCloser, error) {
	if address != updatecheck.GitHubLatestReleaseAPI {
		path, ok := strings.CutPrefix(address, updatecheck.GitHubReleasesURL+"/download/")
		tag, asset, found := strings.Cut(path, "/")
		version, valid := strings.CutPrefix(tag, "v")
		if !valid {
			version, valid = strings.CutPrefix(tag, "cpa-worker-v")
		}
		if !ok || !found || !valid || !stableVersion.MatchString(version) || !safeAsset.MatchString(asset) {
			return nil, errors.New("组件地址无效")
		}
	}
	if timeout <= 0 || timeout > 3*time.Minute {
		timeout = 3 * time.Minute
	}
	client := http.Client{Transport: transport, Timeout: timeout, CheckRedirect: componentRedirect}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil || req.URL.Scheme != "https" || req.URL.User != nil || (req.URL.Host != "github.com" && req.URL.Host != "api.github.com") {
		return nil, errors.New("组件地址无效")
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		retry := !errors.Is(err, errRedirectPolicy) && !errors.Is(err, context.Canceled)
		return nil, &stageError{
			msg:   "无法访问官方 Worker 发布服务：" + updatecheck.SafeErrorText(err, 180),
			cause: err, retry: retry,
		}
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		msg := fmt.Sprintf("官方 Worker 发布服务返回错误：HTTP %d（%s）", resp.StatusCode, http.StatusText(resp.StatusCode))
		retry := resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode >= 500
		return nil, &stageError{msg: msg, cause: errors.New(msg), retry: retry}
	}
	return resp.Body, nil
}

var safeAsset = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,200}$`)

func latestComponent(ctx context.Context, transport http.RoundTripper) (componentVersion, error) {
	body, err := FetchComponent(ctx, transport, updatecheck.GitHubLatestReleaseAPI, 15*time.Second)
	if err != nil {
		return componentVersion{}, err
	}
	defer body.Close()
	var release workerRelease
	const limit = 2 << 20
	b, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil || len(b) > limit || json.Unmarshal(b, &release) != nil || release.Draft || release.Prerelease || !strings.HasPrefix(release.Tag, "v") || !stableVersion.MatchString(release.Tag[1:]) {
		return componentVersion{}, errors.New("无法识别 AMKR 官方稳定版")
	}
	return releaseCandidate(release, SourceBundled)
}

func componentDigest(reader io.Reader) (string, error) {
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(reader, maxWorkerBytes+1))
	if err != nil || n == 0 || n > maxWorkerBytes {
		return "", errors.New("Worker 内容为空、超限或读写失败")
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// 下载文件始终不可执行，只有校验通过才赋予可执行权限。与目标同目录以便最终一次重命名切换。
type fileWriteError struct{ err error }

func (e *fileWriteError) Error() string { return e.err.Error() }
func (e *fileWriteError) Unwrap() error { return e.err }

type stageFileWriter struct {
	f *os.File
	h hash.Hash
}

func (w *stageFileWriter) Write(p []byte) (int, error) {
	n, err := w.f.Write(p)
	if n > 0 {
		_, _ = w.h.Write(p[:n])
	}
	if err != nil {
		return n, &fileWriteError{err: err}
	}
	if n < len(p) {
		return n, &fileWriteError{err: io.ErrShortWrite}
	}
	return n, nil
}

func stageComponent(ctx context.Context, transport http.RoundTripper, binary string, v componentVersion) (_ string, err error) {
	if !v.validRelease() || !safeDir(filepath.Dir(binary)) || filepath.Clean(binary) != binary {
		return "", ErrReleaseConflict
	}
	address := updatecheck.GitHubReleasesURL + "/download/" + v.Tag + "/" + componentName(v.AssetVersion)
	body, err := FetchComponent(ctx, transport, address, 3*time.Minute)
	if err != nil {
		return "", err
	}
	defer body.Close()
	f, err := os.CreateTemp(filepath.Dir(binary), ".amkr-cpa-worker-*")
	if err != nil {
		return "", &stageError{msg: "无法写入 Worker 安装目录（权限、只读或磁盘已满）：" + updatecheck.SafeErrorText(err, 150), cause: err}
	}
	closed := false
	defer func() {
		if !closed {
			_ = f.Close()
		}
		if err != nil {
			_ = os.Remove(f.Name())
		}
	}()
	h := sha256.New()
	n, copyErr := io.Copy(&stageFileWriter{f: f, h: h}, io.LimitReader(body, maxWorkerBytes+1))
	if ctxErr := ctx.Err(); ctxErr != nil {
		return "", ctxErr
	}
	if copyErr != nil {
		var fw *fileWriteError
		if errors.As(copyErr, &fw) {
			return "", &stageError{msg: "Worker 临时文件写入失败（磁盘空间或权限不足）：" + updatecheck.SafeErrorText(fw.err, 140), cause: copyErr}
		}
		return "", &stageError{msg: "Worker 内容为空、超限或读写失败（下载流中断）：" + updatecheck.SafeErrorText(copyErr, 140), cause: copyErr, retry: true}
	}
	if n == 0 {
		return "", &stageError{msg: "Worker 内容为空、超限或读写失败（响应体为空）", cause: io.EOF, retry: true}
	}
	if n > maxWorkerBytes {
		return "", errors.New("Worker 内容超出大小上限")
	}
	digest := hex.EncodeToString(h.Sum(nil))
	if digest != v.Digest {
		err = ErrReleaseConflict
		return "", err
	}
	if syncErr := f.Sync(); syncErr != nil {
		return "", &stageError{msg: "同步保存 Worker 临时文件失败：" + updatecheck.SafeErrorText(syncErr, 140), cause: syncErr}
	}
	closeErr := f.Close()
	closed = true
	if closeErr != nil {
		return "", &stageError{msg: "关闭 Worker 临时文件失败：" + updatecheck.SafeErrorText(closeErr, 140), cause: closeErr}
	}
	if _, err = StagedCandidate(f.Name(), v); err != nil {
		return "", err
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if chmodErr := os.Chmod(f.Name(), 0755); chmodErr != nil {
		return "", &stageError{msg: "无法设置 Worker 执行权限：" + updatecheck.SafeErrorText(chmodErr, 140), cause: chmodErr}
	}
	return f.Name(), nil
}
