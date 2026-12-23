package cpaworker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Sparrived/auto-model-key-router/internal/updatecheck"
)

const (
	releasesAPI  = "https://api.github.com/repos/" + updatecheck.GitHubRepository + "/releases"
	pageSize     = 50
	maxPages     = 12
	maxPageBytes = 4 << 20
)

var (
	ErrIncompleteScan = errors.New("官方 Worker 发布列表扫描不完整，请稍后重新检查")
	ErrRateLimited    = errors.New("GitHub 发布服务已限流，稍后再试")
	defaultDiscovery  = NewDiscovery(nil)
	nextPageLink      = regexp.MustCompile(`(?i)\brel\s*=\s*"?next\b`)
)

// 只缓存解析后的候选及逐页 ETag，不保留整个发布正文或上游提供的下载链接。
type releasePage struct {
	etag        string
	candidates  []Candidate
	more        bool
	unavailable bool
}

// 一个宿主共享一份发布视图。串行入口可取消，不占 Worker 进程锁。
type Discovery struct {
	gate    chan struct{}
	client  *http.Client
	now     func() time.Time
	pages   []releasePage
	until   time.Time
	lastErr error
}

func NewDiscovery(transport http.RoundTripper) *Discovery {
	return &Discovery{gate: make(chan struct{}, 1), client: &http.Client{Transport: transport, CheckRedirect: componentRedirect, Timeout: 15 * time.Second}, now: time.Now}
}

func Discover(ctx context.Context, transport http.RoundTripper, local Candidate, policy string) (Candidate, error) {
	d := defaultDiscovery
	if transport != nil {
		d = NewDiscovery(transport)
	}
	return d.Discover(ctx, local, policy)
}

func (d *Discovery) Discover(ctx context.Context, local Candidate, policy string) (Candidate, error) {
	if err := ctx.Err(); err != nil {
		return Candidate{}, err
	}
	if policy != "manual" && policy != "patch" && policy != "major" && policy != "latest" {
		return Candidate{}, errors.New("未知 Worker 更新范围")
	}
	if policy != "manual" && policy != "latest" && !sha256Text.MatchString(local.Digest) {
		return Candidate{}, ErrUnknownSDK
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	select {
	case d.gate <- struct{}{}:
		defer func() { <-d.gate }()
	case <-ctx.Done():
		return Candidate{}, ctx.Err()
	}
	if !d.now().Before(d.until) {
		pages, err := d.scan(ctx)
		if ctx.Err() != nil {
			return Candidate{}, ctx.Err()
		}
		d.lastErr = err
		if err == nil {
			d.pages = pages
			d.until = d.now().Add(time.Minute)
		} else if !errors.Is(err, ErrRateLimited) {
			d.until = d.now().Add(15 * time.Second)
		}
	}
	if d.lastErr != nil {
		return Candidate{}, d.lastErr
	}
	return selectRelease(d.pages, local, policy)
}

func selectRelease(pages []releasePage, local Candidate, policy string) (Candidate, error) {
	var best Candidate
	var unavailable, compatible bool
	// 同摘要的独立发行版可辅助识别旧安装，不能把随附包 tag 当成 SDK。
	for _, page := range pages {
		for _, v := range page.candidates {
			if local.Tag == v.Tag && local.Digest != v.Digest {
				return Candidate{}, ErrReleaseConflict
			}
			if local.Digest == v.Digest {
				if local.SDKVersion != "" && local.SDKVersion != v.SDKVersion {
					return Candidate{}, ErrReleaseConflict
				}
				local.SDKVersion = v.SDKVersion
			}
		}
	}
	if policy != "manual" && policy != "latest" && !ValidSDK(local.SDKVersion) {
		return Candidate{}, ErrUnknownSDK
	}
	for _, page := range pages {
		unavailable = unavailable || page.unavailable
		for _, v := range page.candidates {
			// latest 只用于提示，跨主版本不能通过安装前的 validRelease。
			if policy != "latest" && !ValidSDK(v.SDKVersion) {
				continue
			}
			compatible = true
			if policy == "patch" && series(v.SDKVersion) != series(local.SDKVersion) {
				continue
			}
			if policy != "latest" && ValidSDK(local.SDKVersion) && CompareSDK(v.SDKVersion, local.SDKVersion) <= 0 {
				continue
			}
			if best.Tag == "" || CompareSDK(v.SDKVersion, best.SDKVersion) > 0 {
				best = v
			}
		}
	}
	if best.Tag != "" {
		return best, nil
	}
	if unavailable && !compatible {
		return Candidate{}, ErrNoPlatform
	}
	return Candidate{}, ErrNoCandidate
}

func series(v string) string { return v[:strings.LastIndexByte(v, '.')] }

func (d *Discovery) scan(ctx context.Context) ([]releasePage, error) {
	var pages []releasePage
	seen := map[string]string{}
	previous := map[string]string{}
	for _, p := range d.pages {
		for _, v := range p.candidates {
			previous[v.Tag] = v.Digest
		}
	}
	for i := 0; i < maxPages; i++ {
		page, err := d.page(ctx, i)
		if err != nil {
			return nil, err
		}
		for _, v := range page.candidates {
			if seen[v.Tag] != "" || previous[v.Tag] != "" && previous[v.Tag] != v.Digest {
				return nil, ErrReleaseConflict
			}
			seen[v.Tag] = v.Digest
		}
		pages = append(pages, page)
		if !page.more {
			return pages, nil
		}
	}
	return nil, ErrIncompleteScan
}

func (d *Discovery) page(ctx context.Context, i int) (releasePage, error) {
	var page releasePage
	url := releasesAPI + "?per_page=" + strconv.Itoa(pageSize) + "&page=" + strconv.Itoa(i+1)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return page, ErrIncompleteScan
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	if i < len(d.pages) && d.pages[i].etag != "" {
		req.Header.Set("If-None-Match", d.pages[i].etag)
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return page, ErrIncompleteScan
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusForbidden, http.StatusTooManyRequests:
		d.until = retryTime(resp.Header, d.now())
		return page, ErrRateLimited
	case http.StatusNotModified:
		if req.Header.Get("If-None-Match") == "" {
			return page, ErrIncompleteScan
		}
		return d.pages[i], nil
	case http.StatusOK:
	default:
		return page, ErrIncompleteScan
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPageBytes+1))
	var releases []workerRelease
	if err != nil || len(body) > maxPageBytes || json.Unmarshal(body, &releases) != nil || releases == nil || len(releases) > pageSize {
		return page, ErrIncompleteScan
	}
	page.etag = resp.Header.Get("ETag")
	// 不跟随任意 Link URL。只根据 next 判断是否继续，自行拼接固定仓库的下一页。
	page.more = len(releases) == pageSize || nextPageLink.MatchString(strings.Join(resp.Header.Values("Link"), ","))
	for _, r := range releases {
		version, ok := strings.CutPrefix(r.Tag, "cpa-worker-v")
		if !ok || !stableVersion.MatchString(version) || r.Draft || r.Prerelease {
			continue
		}
		if published, err := time.Parse(time.RFC3339, r.Published); err != nil || published.IsZero() {
			continue
		}
		c, err := releaseCandidate(r, SourceIndependent)
		if errors.Is(err, ErrNoPlatform) {
			page.unavailable = true
			continue
		}
		if err != nil {
			return page, err
		}
		page.candidates = append(page.candidates, c)
	}
	return page, nil
}

func retryTime(h http.Header, now time.Time) time.Time {
	until := now.Add(time.Minute)
	if value := h.Get("Retry-After"); value != "" {
		if n, err := strconv.ParseUint(value, 10, 32); err == nil {
			until = now.Add(time.Duration(n) * time.Second)
		} else if t, err := http.ParseTime(value); err == nil {
			until = t
		}
	}
	if n, err := strconv.ParseInt(h.Get("X-RateLimit-Reset"), 10, 64); err == nil && time.Unix(n, 0).After(until) {
		until = time.Unix(n, 0)
	}
	return now.Add(max(time.Second, min(until.Sub(now), 24*time.Hour)))
}
