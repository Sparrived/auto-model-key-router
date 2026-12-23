package cpaworker

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type discoveryHTTP func(*http.Request) (*http.Response, error)

func (f discoveryHTTP) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func discoveryReply(code int, content string) *http.Response {
	return &http.Response{StatusCode: code, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(content))}
}
func publishedWorker(v string) string {
	return fmt.Sprintf(`{"tag_name":"cpa-worker-v%s","published_at":"2026-12-10T00:00:00Z","assets":[{"name":%q,"state":"uploaded","size":1,"digest":"sha256:%x","browser_download_url":"http://not-used.invalid"},{"name":"checksums.txt","state":"uploaded","size":1,"digest":"sha256:%x"},{"name":"CLIProxyAPI-LICENSE.txt","state":"uploaded","size":1,"digest":"sha256:%x"}]}`, v, componentName(v), sha256.Sum256([]byte(v)), sha256.Sum256([]byte("manifest")), sha256.Sum256([]byte("license")))
}

func TestDiscoverSDKPoliciesAndCache(t *testing.T) {
	base := Candidate{SDKVersion: "8.1.9", Digest: strings.Repeat("a", 64)}
	var requests int
	d := NewDiscovery(discoveryHTTP(func(r *http.Request) (*http.Response, error) {
		requests++
		if r.URL.Host != "api.github.com" || r.URL.Path != "/repos/Sparrived/auto-model-key-router/releases" {
			t.Fatalf("不应请求 %s", r.URL)
		}
		page := r.URL.Query().Get("page")
		if etag := r.Header.Get("If-None-Match"); etag != "" {
			if etag != `"p`+page+`"` {
				t.Fatal(etag)
			}
			return discoveryReply(304, ""), nil
		}
		entries := []string{publishedWorker("9.0.0"), publishedWorker("8.2.1"), publishedWorker("8.1.7"), publishedWorker("8.1.099"), publishedWorker("8.1.11-rc.1"), strings.Replace(publishedWorker("8.1.60"), `"assets"`, `"draft":true,"assets"`, 1), strings.Replace(publishedWorker("8.1.61"), `"assets"`, `"prerelease":true,"assets"`, 1), strings.Replace(publishedWorker("8.1.18"), "worker_v1_", "worker_v2_", 1), strings.Replace(publishedWorker("8.1.20"), runtime.GOOS+"_"+runtime.GOARCH, "bogus_none", 1)}
		if page == "2" {
			entries = []string{publishedWorker("8.1.10")}
		}
		resp := discoveryReply(200, "["+strings.Join(entries, ",")+"]")
		if page == "1" {
			resp.Header.Set("Link", `<https://api.github.com/repos/Sparrived/auto-model-key-router/releases?page=2>; rel="next"`)
		}
		resp.Header.Set("ETag", `"p`+page+`"`)
		return resp, nil
	}))
	now := time.Now()
	d.now = func() time.Time { return now }
	patch, err := d.Discover(t.Context(), base, "patch")
	if err != nil || patch.SDKVersion != "8.1.10" || patch.Tag != "cpa-worker-v8.1.10" || patch.AssetVersion != patch.SDKVersion || patch.Source != "independent" {
		t.Fatal(patch, err)
	}
	major, err := d.Discover(t.Context(), base, "major")
	if err != nil || major.SDKVersion != "8.2.1" || requests != 2 {
		t.Fatal(major, err, requests)
	}
	if latest, err := d.Discover(t.Context(), base, "latest"); err != nil || latest.SDKVersion != "9.0.0" || latest.validRelease() {
		t.Fatal("跨主版本只能提示", latest, err)
	}
	now = now.Add(time.Hour)
	if _, err := d.Discover(t.Context(), patch, "patch"); !errors.Is(err, ErrNoCandidate) || requests != 4 {
		t.Fatal("304 必须沿用全部页", requests, err)
	}
	patch.Digest = strings.Repeat("b", 64)
	if _, err := d.Discover(t.Context(), patch, "patch"); !errors.Is(err, ErrReleaseConflict) {
		t.Fatal("同 tag 摘要变化未报警", err)
	}
	if _, err := d.Discover(t.Context(), Candidate{}, "patch"); !errors.Is(err, ErrUnknownSDK) {
		t.Fatal("自动安装缺少基线", err)
	}
}

func TestDiscoverIncompleteAndThrottled(t *testing.T) {
	for _, code := range []int{403, 429} {
		calls := 0
		d := NewDiscovery(discoveryHTTP(func(r *http.Request) (*http.Response, error) {
			calls++
			if calls == 1 {
				p := discoveryReply(200, "["+publishedWorker("8.1.99")+"]")
				p.Header.Set("Link", `<https://api.github.com/repos/Sparrived/auto-model-key-router/releases?page=2>; rel="next"`)
				return p, nil
			}
			p := discoveryReply(code, "")
			p.Header.Set("Retry-After", "300")
			return p, nil
		}))
		for range 2 {
			if c, err := d.Discover(t.Context(), Candidate{}, "manual"); err == nil || c.Tag != "" {
				t.Fatal(c, err)
			}
		}
		if calls != 2 {
			t.Fatal("未遵循限流退避", calls)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := d.Discover(ctx, Candidate{}, "manual"); !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	}
}

func TestWorkerBuildInfoAndLegacyMetadata(t *testing.T) {
	mod := &debug.Module{Path: sdkModule, Version: "v8.1.36"}
	info := &debug.BuildInfo{Path: workerModule, Main: debug.Module{Path: workerModule}, Deps: []*debug.Module{mod}, Settings: []debug.BuildSetting{{Key: "GOOS", Value: runtime.GOOS}, {Key: "GOARCH", Value: runtime.GOARCH}}}
	if sdk := workerSDK(info, false); sdk != "8.1.36" {
		t.Fatal(sdk)
	}
	info.Settings = append(info.Settings, debug.BuildSetting{Key: "vcs.modified", Value: "true"})
	if workerSDK(info, false) != "" || workerSDK(info, true) != "8.1.36" {
		t.Fatal("自定义构建需要已核对的发布摘要")
	}
	mod.Replace = &debug.Module{Path: "../fork"}
	if workerSDK(info, true) != "" {
		t.Fatal("不能信任 replace")
	}
	mod.Replace = nil
	info.Path = "other"
	if workerSDK(info, true) != "" {
		t.Fatal("不能信任其他应用")
	}
	path := filepath.Join(t.TempDir(), "worker")
	if err := os.WriteFile(path, []byte("legacy"), 0600); err != nil {
		t.Fatal(err)
	}
	digest, _ := localDigest(path)
	v, err := LocalCandidate(path, Candidate{Version: "8.0.1", Digest: digest})
	if err != nil || v.SDKVersion != "" || v.Version != "8.0.1" {
		t.Fatal(v, err)
	}
}

func TestDiscoveryIncompleteMetadata(t *testing.T) {
	valid := publishedWorker("8.1.50")
	const tag = "cpa-worker-v8.1.50"
	for _, tc := range []struct {
		name, body string
		want       error
	}{
		{"protocol", strings.Replace(valid, "worker_v1_", "worker_v2_", 1), ErrNoPlatform},
		{"platform", strings.Replace(valid, runtime.GOOS+"_"+runtime.GOARCH, "bogus_os", 1), ErrNoPlatform},
		{"digest_missing", strings.Replace(valid, "sha256:", "md5:", 1), ErrReleaseConflict},
		{"missing_checksums", strings.Replace(valid, "checksums.txt", "incomplete", 1), ErrReleaseConflict},
		{"missing_license", strings.Replace(valid, "CLIProxyAPI-LICENSE.txt", "incomplete", 1), ErrReleaseConflict},
		{"duplicate", valid + "," + valid, ErrReleaseConflict},
		{"duplicate_asset", strings.Replace(valid, `"assets":[`, `"assets":[{"name":"`+componentName("8.1.50")+`","digest":"sha256:`+strings.Repeat("a", 64)+`"},`, 1), ErrReleaseConflict},
		{"bad_tag", strings.Replace(valid, tag, tag+"/edit", 1), ErrNoCandidate},
		{"unpublished", strings.Replace(valid, "2026-12-10T00:00:00Z", "", 1), ErrNoCandidate},
		{"oversized", strings.Repeat(" ", maxPageBytes), ErrIncompleteScan},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := discoveryHTTP(func(r *http.Request) (*http.Response, error) { return discoveryReply(200, "["+tc.body+"]"), nil })
			if c, err := Discover(t.Context(), rt, Candidate{}, "manual"); !errors.Is(err, tc.want) || c.Tag != "" {
				t.Fatal(c, err)
			}
		})
	}
	count := 0
	forever := discoveryHTTP(func(r *http.Request) (*http.Response, error) {
		count++
		resp := discoveryReply(200, "[]")
		resp.Header.Set("Link", `<https://not-github.invalid/>; rel="next"`)
		return resp, nil
	})
	if _, err := Discover(t.Context(), forever, Candidate{}, "manual"); !errors.Is(err, ErrIncompleteScan) || count > maxPages {
		t.Fatal(count, err)
	}
}

func TestIndependentStageRequiresSDK(t *testing.T) {
	var calls int
	rt := discoveryHTTP(func(r *http.Request) (*http.Response, error) {
		calls++
		switch r.URL.Host {
		case "api.github.com":
			return discoveryReply(200, "["+publishedWorker("8.1.50")+"]"), nil
		case "github.com":
			if r.URL.Scheme != "https" || r.URL.Path != "/Sparrived/auto-model-key-router/releases/download/cpa-worker-v8.1.50/"+componentName("8.1.50") {
				t.Fatal(r.URL)
			}
			return discoveryReply(200, "8.1.50"), nil // 摘要正确、不是 Worker。
		}
		t.Fatalf("非法地址 %s", r.URL)
		return nil, nil
	})
	v, err := Discover(t.Context(), rt, Candidate{}, "manual")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "worker")
	if _, err = stageComponent(t.Context(), rt, path, v); !errors.Is(err, ErrReleaseConflict) {
		t.Fatal(err)
	}
	v.Tag = "../invalid"
	if _, err = stageComponent(t.Context(), rt, path, v); err == nil || calls != 2 {
		t.Fatal("不可信 tag 进入下载", calls, err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) > 0 {
		t.Fatal("遗留临时文件", err)
	}
}

func TestDiscoverDigestEvidenceAndNoDowngrade(t *testing.T) {
	old, latest := publishedWorker("8.1.9"), publishedWorker("8.1.10")
	d := NewDiscovery(discoveryHTTP(func(*http.Request) (*http.Response, error) { return discoveryReply(200, "["+old+","+latest+"]"), nil }))
	local := Candidate{Version: "8.99.99", Digest: fmt.Sprintf("%x", sha256.Sum256([]byte("8.1.9")))}
	if c, err := d.Discover(t.Context(), local, "patch"); err != nil || c.SDKVersion != "8.1.10" {
		t.Fatal("真实独立摘要可辅助判定旧安装", c, err)
	}
	local.Digest = strings.Repeat("e", 64)
	if _, err := d.Discover(t.Context(), local, "patch"); !errors.Is(err, ErrUnknownSDK) {
		t.Fatal("旧版资产号不得推断 SDK", err)
	}
	for _, sdk := range []string{"8.1.10", "8.1.11", "8.2.0"} {
		local.SDKVersion = sdk
		if _, err := d.Discover(t.Context(), local, "manual"); !errors.Is(err, ErrNoCandidate) {
			t.Fatal("同版或更高版本不应被替换", sdk, err)
		}
	}
}

func TestFetchComponentRejectsExternalURLs(t *testing.T) {
	fake := discoveryHTTP(func(*http.Request) (*http.Response, error) {
		t.Fatal("不可信地址不得开始传输")
		return nil, nil
	})
	for _, address := range []string{"http://github.com/Sparrived/auto-model-key-router/releases/download/v8.1.1/amkr", "https://github.com/other/repo/releases/download/v8.1.1/amkr", "https://github.com/Sparrived/auto-model-key-router/releases/download/v8.1.1/../amkr"} {
		if _, err := FetchComponent(t.Context(), fake, address, time.Second); err == nil {
			t.Fatal(address)
		}
	}
}

func TestDiscoverySharedCancellation(t *testing.T) {
	started := make(chan struct{})
	var calls atomic.Int32
	d := NewDiscovery(discoveryHTTP(func(r *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			close(started)
			<-r.Context().Done()
			return nil, r.Context().Err()
		}
		return discoveryReply(200, "["+publishedWorker("8.1.35")+"]"), nil
	}))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	first := make(chan error, 1)
	go func() { _, err := d.Discover(ctx, Candidate{}, "manual"); first <- err }()
	<-started
	const users = 12
	results := make(chan error, users)
	for range users {
		go func() { _, err := d.Discover(t.Context(), Candidate{}, "manual"); results <- err }()
	}
	cancel()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	for range users {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if calls.Load() != 2 {
		t.Fatal("同一批检查未共用发布视图", calls.Load())
	}
}
