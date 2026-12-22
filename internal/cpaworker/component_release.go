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

var stableVersion = regexp.MustCompile(`^[0-9]{1,9}\.[0-9]{1,9}\.[0-9]{1,9}$`)
var sha256Text = regexp.MustCompile(`^[a-f0-9]{64}$`)

func componentName(version string) string {
	name := "amkr-cpa-worker_v1_" + version + "_" + runtime.GOOS + "_" + runtime.GOARCH
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return name
}

type componentVersion struct {
	Version string `json:"version"`
	Digest  string `json:"sha256"`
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

func fetchComponent(ctx context.Context, transport http.RoundTripper, address string, timeout time.Duration) (io.ReadCloser, error) {
	client := http.Client{Transport: transport, Timeout: timeout, CheckRedirect: componentRedirect}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, errors.New("组件地址无效")
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, errors.New("无法访问官方 Worker 发布服务")
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, errors.New("官方 Worker 发布服务返回错误：" + http.StatusText(resp.StatusCode))
	}
	return resp.Body, nil
}

func latestComponent(ctx context.Context, transport http.RoundTripper) (componentVersion, error) {
	body, err := fetchComponent(ctx, transport, updatecheck.GitHubLatestReleaseAPI, 15*time.Second)
	if err != nil {
		return componentVersion{}, err
	}
	defer body.Close()
	var release struct {
		Tag        string                          `json:"tag_name"`
		Draft      bool                            `json:"draft"`
		Prerelease bool                            `json:"prerelease"`
		Assets     []struct{ Name, Digest string } `json:"assets"`
	}
	const limit = 2 << 20
	b, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil || len(b) > limit || json.Unmarshal(b, &release) != nil || release.Draft || release.Prerelease || !strings.HasPrefix(release.Tag, "v") || !stableVersion.MatchString(release.Tag[1:]) {
		return componentVersion{}, errors.New("无法识别 AMKR 官方稳定版")
	}
	v := componentVersion{Version: release.Tag[1:]}
	for _, asset := range release.Assets {
		if asset.Name != componentName(v.Version) {
			continue
		}
		digest, ok := strings.CutPrefix(asset.Digest, "sha256:")
		if v.Digest != "" || !ok || !sha256Text.MatchString(digest) {
			return componentVersion{}, errors.New("官方 Worker 校验摘要缺失或冲突")
		}
		v.Digest = digest
	}
	if v.Digest == "" {
		return componentVersion{}, errors.New("最新稳定版未发布适配当前平台和启动协议的 Worker")
	}
	return v, nil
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
	address := updatecheck.GitHubReleasesURL + "/download/v" + v.Version + "/" + componentName(v.Version)
	body, err := fetchComponent(ctx, transport, address, 3*time.Minute)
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
		err = errors.New("Worker SHA-256 校验失败，未安装")
	}
	if err == nil && (f.Chmod(0755) != nil || f.Sync() != nil) {
		err = errors.New("无法保存 Worker 文件")
	}
	if closeErr := f.Close(); err == nil && closeErr != nil {
		err = errors.New("Worker 文件写入失败")
	}
	if err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}
