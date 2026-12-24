package mediaadapter

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

// FetchKind 指定要获取的媒体种类，用于响应 MIME 与魔数校验。
type FetchKind int

const (
	FetchImage FetchKind = iota
	FetchVideo
)

// FetchPolicy 是一次受控媒体下载的安全策略（按实际命中的 provider / target 构造）。
type FetchPolicy struct {
	MaxBytes     int64
	Timeout      time.Duration
	MaxRedirects int

	// AllowedOrigins 是管理员在该 provider / target 的 media_adapter 中显式列出的
	// 可信媒体 origin（精确 scheme://host:port 匹配，允许其解析到私网/回环 IP）。
	AllowedOrigins []string
	// SameOrigin 是当前目标供应商 base_url 的 origin；仅当 SameOriginPathPrefix
	// 非空且请求路径以它开头时才允许该 origin 解析到私网/回环 IP（用于 Flow2API 自身 /tmp/ 缓存）。
	SameOrigin           string
	SameOriginPathPrefix string
	// AllowedHosts 可选的域名白名单（若非空，非精确可信 origin 的 URL 必须命中其中之一）。
	AllowedHosts []string
	// RejectStatus 是安全策略拒绝（SSRF/白名单/origin）时返回的状态码（输入 URL 用 400，输出下载用 502）。
	RejectStatus int
}

// FetchedMedia 是受控下载并验证后的媒体字节。
type FetchedMedia struct {
	Bytes []byte
	MIME  string
}

// Fetcher 是媒体下载接缝，便于测试与替换实现。
type Fetcher interface {
	Fetch(ctx context.Context, rawURL string, policy FetchPolicy, kind FetchKind) (*FetchedMedia, *Error)
}

// FetchPolicyFor 为某个目标构造媒体获取策略。
func FetchPolicyFor(cfg EffectiveConfig, providerBaseURL string, kind FetchKind) FetchPolicy {
	policy := FetchPolicy{
		MaxRedirects:   3,
		AllowedOrigins: append([]string(nil), cfg.AllowedMediaOrigins...),
		RejectStatus:   http.StatusBadRequest,
	}
	if origin, err := OriginOf(providerBaseURL); err == nil {
		policy.SameOrigin = origin
		if cfg.Profile == ProfileFlow {
			policy.SameOriginPathPrefix = "/tmp/"
		}
	}
	switch kind {
	case FetchVideo:
		policy.MaxBytes = 512 << 20
		policy.Timeout = 180 * time.Second
	default:
		policy.MaxBytes = cfg.MaxImageBytes
		policy.Timeout = 30 * time.Second
	}
	return policy
}

// OutputFetchPolicyFor 返回下载生成结果（b64_json / 视频成品）用的策略：
// 拒绝内网/SSRF 时归为媒体下载失败（502）而非客户端参数错误。
func OutputFetchPolicyFor(cfg EffectiveConfig, providerBaseURL string, kind FetchKind) FetchPolicy {
	p := FetchPolicyFor(cfg, providerBaseURL, kind)
	p.RejectStatus = http.StatusBadGateway
	if kind == FetchImage {
		p.MaxBytes = 64 << 20
		p.Timeout = 60 * time.Second
	}
	return p
}

type ipResolver interface {
	LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error)
}

type hopContextKey struct{}

type hopContext struct {
	allowPrivate bool
	rejectStatus int
}

// SafeFetcher 是带 SSRF 防护、IP 固定、并发闸门、大小/超时/MIME 校验的媒体下载器。
//
// 安全要点：
//   - 不使用环境代理（Proxy=nil），避免代理绕过本机 DNS 解析与 IP 校验；
//   - 每次 TCP 连接都在自定义 DialContext 中重新解析域名、逐个校验 IP 后直连已验证的 IP
//     字面量，消除“预检与拨号之间 DNS 重绑定”窗口；
//   - 禁用 keep-alive，避免在“同主机不同路径规则”之间复用旧策略下建立的连接；
//   - 每一跳重定向都重新校验 origin/路径规则，从不发送 Authorization / Cookie。
type SafeFetcher struct {
	sem          chan struct{}
	transport    *http.Transport
	resolver     ipResolver
	maxRedirects int
	// dialOverride 仅用于包内测试把“已验证的 IP 字面量地址”转发到本地测试服务器；生产恒为 nil。
	dialOverride func(ctx context.Context, network, address string) (net.Conn, error)
}

// NewSafeFetcher 构造默认生产下载器（最多 16 个并发下载）。
func NewSafeFetcher() *SafeFetcher {
	return NewSafeFetcherWithLimits(16, nil)
}

// NewSafeFetcherWithLimits 构造下载器，便于测试注入解析器与并发上限。
func NewSafeFetcherWithLimits(maxConcurrent int, resolver ipResolver) *SafeFetcher {
	if maxConcurrent <= 0 {
		maxConcurrent = 16
	}
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	f := &SafeFetcher{
		sem:      make(chan struct{}, maxConcurrent),
		resolver: resolver,
	}
	transport := &http.Transport{
		Proxy:                 nil,
		DialContext:           f.dialContext,
		DisableCompression:    true,
		DisableKeepAlives:     true,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		ExpectContinueTimeout: 5 * time.Second,
		MaxConnsPerHost:       8,
		ForceAttemptHTTP2:     false,
		TLSNextProto:          map[string]func(string, *tls.Conn) http.RoundTripper{},
	}
	f.transport = transport
	return f
}

// Close 关闭空闲连接（SafeFetcher 默认禁用 keep-alive，此方法供宿主清理接口对称调用）。
func (f *SafeFetcher) CloseIdleConnections() {
	if f != nil && f.transport != nil {
		f.transport.CloseIdleConnections()
	}
}

func (f *SafeFetcher) Fetch(ctx context.Context, rawURL string, policy FetchPolicy, kind FetchKind) (*FetchedMedia, *Error) {
	if policy.MaxBytes <= 0 {
		if kind == FetchVideo {
			policy.MaxBytes = 512 << 20
		} else {
			policy.MaxBytes = 20 << 20
		}
	}
	if policy.Timeout <= 0 {
		if kind == FetchVideo {
			policy.Timeout = 180 * time.Second
		} else {
			policy.Timeout = 30 * time.Second
		}
	}
	if policy.MaxRedirects < 0 {
		policy.MaxRedirects = 0
	}
	if policy.MaxRedirects == 0 {
		policy.MaxRedirects = 3
	}
	if policy.MaxRedirects > 5 {
		policy.MaxRedirects = 5
	}
	if policy.RejectStatus == 0 {
		policy.RejectStatus = http.StatusBadRequest
	}

	select {
	case f.sem <- struct{}{}:
		defer func() { <-f.sem }()
	case <-ctx.Done():
		return nil, NewError(http.StatusRequestTimeout, "request_canceled", StageCanceled, "媒体下载已取消")
	}

	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return nil, NewError(policy.RejectStatus, "invalid_media_url", StageClientValidation, "媒体 URL 格式无效")
	}
	if err := validateFetchURL(u, policy); err != nil {
		return nil, AsError(err)
	}

	ctx, cancel := context.WithTimeout(ctx, policy.Timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, NewError(policy.RejectStatus, "invalid_media_url", StageClientValidation, "媒体 URL 无效")
	}
	if kind == FetchVideo {
		req.Header.Set("Accept", "video/mp4,video/webm,video/quicktime;q=0.9,*/*;q=0.2")
	} else {
		req.Header.Set("Accept", "image/png,image/jpeg,image/webp,image/gif;q=0.9,*/*;q=0.2")
	}
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("User-Agent", "AMKR-MediaFetcher/1.0")

	rt := &policyRoundTripper{base: f.transport, policy: policy}
	client := &http.Client{
		Transport: rt,
		CheckRedirect: func(next *http.Request, via []*http.Request) error {
			if len(via) > policy.MaxRedirects {
				return NewError(policy.RejectStatus, "media_redirect_blocked", StageMediaDownload, "媒体下载重定向次数超过上限（%d）", policy.MaxRedirects)
			}
			if err := validateFetchURL(next.URL, policy); err != nil {
				return err
			}
			// 明确不携带任何凭据；即便将来有自定义头也在重定向上剔除。
			for _, h := range []string{"Authorization", "Cookie", "Proxy-Authorization", "X-Api-Key"} {
				next.Header.Del(h)
			}
			return nil
		},
	}

	resp, err := client.Do(req)
	if err != nil {
		var ae *Error
		if errors.As(err, &ae) && ae != nil {
			return nil, ae
		}
		if ctx.Err() != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return nil, &Error{Status: http.StatusGatewayTimeout, Code: "media_download_timeout", Stage: StageMediaDownload, Message: "媒体下载超时"}
			}
			return nil, &Error{Status: 499, Code: "request_canceled", Stage: StageCanceled, Message: "媒体下载已取消"}
		}
		// 不回显 err.Error()：url.Error 会带上完整签名 URL。
		return nil, NewError(http.StatusBadGateway, "media_download_failed", StageMediaDownload, "媒体下载失败（连接失败或目标被安全策略拒绝）")
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, NewError(http.StatusBadGateway, "media_download_http_error", StageMediaDownload, "媒体下载返回非成功状态 HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength > policy.MaxBytes {
		return nil, NewError(http.StatusBadGateway, "media_too_large", StageMediaDownload, "媒体文件超过大小上限（%d 字节）", policy.MaxBytes)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, policy.MaxBytes+1))
	if err != nil {
		if ctx.Err() != nil {
			return nil, &Error{Status: http.StatusGatewayTimeout, Code: "media_download_timeout", Stage: StageMediaDownload, Message: "媒体下载超时或中断"}
		}
		return nil, NewError(http.StatusBadGateway, "media_download_failed", StageMediaDownload, "读取媒体内容失败")
	}
	if int64(len(data)) > policy.MaxBytes {
		return nil, NewError(http.StatusBadGateway, "media_too_large", StageMediaDownload, "媒体文件超过大小上限（%d 字节）", policy.MaxBytes)
	}
	if len(data) == 0 {
		return nil, NewError(http.StatusBadGateway, "empty_media", StageMediaDownload, "媒体内容为空")
	}

	var mediaMIME string
	if kind == FetchVideo {
		mediaMIME = SniffVideoMIME(data)
	} else {
		mediaMIME = SniffImageMIME(data)
	}
	if mediaMIME == "" {
		// 不信任扩展名与 Content-Type；也不把上游给的 text/html 等标签带进错误响应。
		return nil, NewError(http.StatusBadGateway, "unsupported_media_type", StageMediaDownload, "下载内容不是允许的真实媒体格式（已拒绝 HTML/SVG/伪造 MIME）")
	}
	return &FetchedMedia{Bytes: data, MIME: mediaMIME}, nil
}

func validateFetchURL(u *url.URL, policy FetchPolicy) error {
	if u == nil {
		return NewError(policy.RejectStatus, "invalid_media_url", StageMediaDownload, "媒体 URL 为空")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return NewError(policy.RejectStatus, "ssrf_blocked", StageMediaDownload, "媒体 URL 协议仅允许 http/https")
	}
	if u.User != nil || u.Hostname() == "" {
		return NewError(policy.RejectStatus, "invalid_media_url", StageMediaDownload, "媒体 URL 不能包含用户凭据或缺失主机名")
	}
	if strings.Contains(u.Hostname(), "%") {
		return NewError(policy.RejectStatus, "ssrf_blocked", StageMediaDownload, "媒体 URL 不允许带 IPv6 zone")
	}
	if len(policy.AllowedHosts) > 0 && !originExplicitlyAllowed(u, policy) {
		host := strings.ToLower(u.Hostname())
		allowed := false
		for _, h := range policy.AllowedHosts {
			if strings.ToLower(strings.TrimSpace(h)) == host {
				allowed = true
				break
			}
		}
		if !allowed {
			return NewError(policy.RejectStatus, "media_host_not_allowed", StageMediaDownload, "媒体 URL 域名不在允许列表中")
		}
	}
	return nil
}

func originExplicitlyAllowed(u *url.URL, policy FetchPolicy) bool {
	origin, err := OriginOf(u.String())
	if err != nil {
		return false
	}
	for _, allowed := range policy.AllowedOrigins {
		if norm, err := NormalizeOrigin(allowed); err == nil && norm == origin {
			return true
		}
	}
	return false
}

func allowPrivateForURL(u *url.URL, policy FetchPolicy) bool {
	if u == nil {
		return false
	}
	origin, err := OriginOf(u.String())
	if err != nil {
		return false
	}
	for _, allowed := range policy.AllowedOrigins {
		if norm, err := NormalizeOrigin(allowed); err == nil && norm == origin {
			return true
		}
	}
	if policy.SameOrigin != "" && policy.SameOriginPathPrefix != "" && origin == policy.SameOrigin {
		return strings.HasPrefix(u.EscapedPath(), policy.SameOriginPathPrefix) || strings.HasPrefix(u.Path, policy.SameOriginPathPrefix)
	}
	return false
}

type policyRoundTripper struct {
	base   http.RoundTripper
	policy FetchPolicy
}

func (r *policyRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	// 每个跳步独立计算 allowPrivate，避免重定向继承上一跳的私网许可。
	allowPrivate := allowPrivateForURL(req.URL, r.policy)
	if ip := net.ParseIP(req.URL.Hostname()); ip != nil && !ipAllowedForFetch(ip, allowPrivate) {
		return nil, NewError(r.policy.RejectStatus, "ssrf_blocked", StageMediaDownload, "媒体 URL 指向受保护的内网/保留 IP，已被安全策略拒绝")
	}
	ctx := context.WithValue(req.Context(), hopContextKey{}, hopContext{
		allowPrivate: allowPrivate, rejectStatus: r.policy.RejectStatus,
	})
	return r.base.RoundTrip(req.WithContext(ctx))
}

func (f *SafeFetcher) dialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, NewError(http.StatusBadGateway, "media_download_failed", StageMediaDownload, "媒体地址无效")
	}
	hop, _ := ctx.Value(hopContextKey{}).(hopContext)
	rejectStatus := hop.rejectStatus
	if rejectStatus == 0 {
		rejectStatus = http.StatusBadRequest
	}
	if strings.Contains(host, "%") {
		return nil, NewError(rejectStatus, "ssrf_blocked", StageMediaDownload, "媒体地址不允许带 IPv6 zone")
	}

	var candidates []net.IP
	if literal := net.ParseIP(host); literal != nil {
		candidates = []net.IP{literal}
	} else {
		ips, err := f.resolver.LookupIPAddr(ctx, host)
		if err != nil || len(ips) == 0 {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, NewError(http.StatusBadGateway, "media_download_dns", StageMediaDownload, "媒体域名解析失败")
		}
		for _, item := range ips {
			candidates = append(candidates, item.IP)
		}
	}

	var allowed []net.IP
	for _, ip := range candidates {
		if ipAllowedForFetch(ip, hop.allowPrivate) {
			allowed = append(allowed, ip)
		}
	}
	if len(allowed) == 0 {
		return nil, NewError(rejectStatus, "ssrf_blocked", StageMediaDownload, "媒体域名解析到受保护的内网/回环/链路本地/元数据 IP，已被安全策略拒绝")
	}

	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: -1}
	var lastErr error
	for _, ip := range allowed {
		dialAddr := net.JoinHostPort(ip.String(), port)
		if f.dialOverride != nil {
			conn, err := f.dialOverride(ctx, network, dialAddr)
			if err == nil {
				return conn, nil
			}
			lastErr = err
			continue
		}
		conn, err := dialer.DialContext(ctx, network, dialAddr)
		if err == nil {
			return conn, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	if lastErr == nil {
		lastErr = errors.New("no reachable validated IP")
	}
	return nil, lastErr
}

var alwaysBlockedCIDRs = func() []netip.Prefix {
	blocks := []string{
		"0.0.0.0/8", "100.64.0.0/10", "169.254.0.0/16", "192.0.0.0/24", "192.0.2.0/24",
		"198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4",
		"fe80::/10", "100::/64", "2001:0000::/32", "2001:db8::/32", "2002::/16",
	}
	out := make([]netip.Prefix, 0, len(blocks))
	for _, b := range blocks {
		out = append(out, netip.MustParsePrefix(b))
	}
	return out
}()

func ipAllowedForFetch(raw net.IP, allowPrivate bool) bool {
	addr, ok := netip.AddrFromSlice(raw)
	if !ok {
		return false
	}
	addr = addr.Unmap() // IPv4-mapped IPv6（::ffff:127.0.0.1）必须折叠后再判私网
	if !addr.IsValid() || addr.IsUnspecified() || addr.IsMulticast() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() {
		return false
	}
	for _, block := range alwaysBlockedCIDRs {
		if block.Contains(addr) {
			return false
		}
	}
	if allowPrivate {
		// 显式可信 origin 只允许常规私网与回环，绝不放宽链路本地/元数据/CGNAT。
		return addr.IsLoopback() || addr.IsPrivate()
	}
	if addr.IsLoopback() || addr.IsPrivate() {
		return false
	}
	return true
}

// SniffImageMIME 按文件真实魔数识别图片 MIME；返回空串表示不是允许的非活动内容格式。
func SniffImageMIME(data []byte) string {
	if len(data) >= 8 && string(data[:8]) == "\x89PNG\r\n\x1a\n" {
		return "image/png"
	}
	if len(data) >= 3 && data[0] == 0xff && data[1] == 0xd8 && data[2] == 0xff {
		return "image/jpeg"
	}
	if len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP" {
		return "image/webp"
	}
	if len(data) >= 6 && (string(data[:6]) == "GIF87a" || string(data[:6]) == "GIF89a") {
		return "image/gif"
	}
	return ""
}

// SniffVideoMIME 按容器头识别常见视频格式（MP4/MOV ftyp 或 WebM EBML 头）。
func SniffVideoMIME(data []byte) string {
	if len(data) >= 12 && string(data[4:8]) == "ftyp" {
		brand := string(data[8:12])
		if brand == "qt  " {
			return "video/quicktime"
		}
		return "video/mp4"
	}
	if len(data) >= 4 && data[0] == 0x1a && data[1] == 0x45 && data[2] == 0xdf && data[3] == 0xa3 {
		return "video/webm"
	}
	return ""
}

// ExtensionForMIME 返回用于本地临时/成品文件的安全扩展名（仅由已验证 MIME 推导）。
func ExtensionForMIME(mimeType string) string {
	switch strings.ToLower(mimeType) {
	case "image/png":
		return ".png"
	case "image/jpeg":
		return ".jpg"
	case "image/webp":
		return ".webp"
	case "image/gif":
		return ".gif"
	case "video/webm":
		return ".webm"
	case "video/quicktime":
		return ".mov"
	default:
		return ".mp4"
	}
}
