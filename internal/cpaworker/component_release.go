package cpaworker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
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
		return errors.New("拒绝组件重定向")
	}
	switch req.URL.Host {
	case "release-assets.githubusercontent.com", "objects.githubusercontent.com":
		return nil
	}
	return errors.New("拒绝非官方组件地址")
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
		return nil, errors.New("无法访问官方 Worker 发布服务")
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, errors.New("官方 Worker 发布服务返回错误：" + http.StatusText(resp.StatusCode))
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
func stageComponent(ctx context.Context, transport http.RoundTripper, binary string, v componentVersion) (string, error) {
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
		return "", errors.New("无法写入 Worker 安装目录")
	}
	digest, err := componentDigest(io.TeeReader(body, f))
	if err == nil && digest != v.Digest {
		err = ErrReleaseConflict
	}
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if err == nil && f.Sync() != nil {
		err = errors.New("无法保存 Worker 文件")
	}
	if closeErr := f.Close(); err == nil && closeErr != nil {
		err = errors.New("Worker 文件写入失败")
	}
	if err == nil {
		_, err = StagedCandidate(f.Name(), v)
	}
	if err == nil && ctx.Err() != nil {
		err = ctx.Err()
	}
	if err == nil && os.Chmod(f.Name(), 0755) != nil {
		err = errors.New("无法设置 Worker 执行权限")
	}
	if err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}
