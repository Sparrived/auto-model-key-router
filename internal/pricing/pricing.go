// Package pricing 维护只读价格快照。LiteLLM 优先、models.dev 补缺，仅接受原厂分组。
// 供应商过滤不影响 models.dev 的类型及元数据索引。各来源有独立 ETag 和失败退避。
package pricing

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Sparrived/auto-model-key-router/internal/canonical"
	"github.com/Sparrived/auto-model-key-router/internal/modelkind"
)

const (
	// SourceURL 是 models.dev 的完整目录。
	SourceURL  = "https://models.dev/api.json"
	LiteLLMURL = "https://raw.githubusercontent.com/BerriAI/litellm/main/model_prices_and_context_window.json"
	// DocumentVersion 是 /ui/pricing.json 的载荷版本。前端据此判断能否解析，
	// 字段形状有破坏性变化时 +1。
	DocumentVersion = 1
	// DefaultTTL 是目录的保鲜期。
	//
	// models.dev 的 Cache-Control 是 "public, must-revalidate, max-age=0" 且带
	// ETag，条件请求命中时回 304，因此到期后是一次廉价的复验而不是重新下载
	// 4.7 MB。
	DefaultTTL = 6 * time.Hour
	// DefaultRetry 是取回失败后的重试间隔。失败时不丢弃已有目录，
	// 这个间隔只用来避免每次读都重试。
	DefaultRetry = 5 * time.Minute
	// DefaultTimeout 是单次取回的整体超时。
	//
	// 给得宽松是有意的：目录有 4.7 MB，冷取实测 4 秒、慢链路上见过 35 秒，而刷新只
	// 跑在后台循环里、**不阻塞任何请求**，所以宁可多等也不要误判成失败。它同时也是
	// HTTPFetcher 施加在单次请求上的截止时间；cmd/amkr 的 http.Client.Timeout 取同一
	// 个量级，两者不会互相截断。
	DefaultTimeout = 90 * time.Second

	// userAgent 让上游的访问日志能认出请求来源。
	userAgent = "auto-model-key-router (pricing catalog)"
)

// Entry 是一个模型的价格，单位是 **USD / 100 万 token**（与 models.dev 一致）。
//
// 缓存价用指针：缺失与「0 元」是两回事——缺失时计费要回退到输入价（否则缓存读会被
// 算成免费，凭空压低成本），而真正的 0 表示上游明确免费。
type Entry struct {
	Input          float64            `json:"input"`
	Output         float64            `json:"output"`
	CacheRead      *float64           `json:"cache_read,omitempty"`
	CacheWrite     *float64           `json:"cache_write,omitempty"`
	Vendor         string             `json:"vendor"`
	Source         string             `json:"source"`
	SourceURL      string             `json:"source_url,omitempty"`
	Tiers          []Tier             `json:"tiers,omitempty"`
	ImageInput     *float64           `json:"image_input,omitempty"`
	ImageCacheRead *float64           `json:"image_cache_read,omitempty"`
	ImageOutput    *float64           `json:"image_output,omitempty"`
	PerImage       *float64           `json:"per_image,omitempty"`
	PerInputImage  *float64           `json:"per_input_image,omitempty"`
	VideoSeconds   map[string]float64 `json:"video_seconds,omitempty"`
	OffPeak        *Tier              `json:"off_peak,omitempty"`
	Priority       *Tier              `json:"priority,omitempty"`
	Batch          *Tier              `json:"batch,omitempty"`
}

// Tier 以一次请求的完整输入量选档。无阈值的服务档或时段价格不设置 Above。
type Tier struct {
	Above          int64        `json:"above,omitempty"`
	Inclusive      bool         `json:"inclusive,omitempty"`
	Input          float64      `json:"input"`
	Output         float64      `json:"output"`
	CacheRead      *float64     `json:"cache_read,omitempty"`
	CacheWrite     *float64     `json:"cache_write,omitempty"`
	ImageInput     *float64     `json:"image_input,omitempty"`
	ImageCacheRead *float64     `json:"image_cache_read,omitempty"`
	ImageOutput    *float64     `json:"image_output,omitempty"`
	Tiers          []Tier       `json:"tiers,omitempty"`
	Windows        []TimeWindow `json:"windows,omitempty"`
}

// TimeWindow 使用 UTC，星期一至日为 1..7，分钟区间左闭右开，午夜终点为 1440。
type TimeWindow struct {
	Weekdays    []int `json:"weekdays"`
	StartMinute int   `json:"start_minute"`
	EndMinute   int   `json:"end_minute"`
}

// Index 为只读价格快照，不能修改其映射、切片或指针指向的值。
type Index map[string]Entry

func (c *Catalog) Index() Index {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.snap == nil {
		return nil
	}
	return c.snap.index
}

func (i Index) Lookup(id string) (Entry, bool) {
	id = strings.ToLower(strings.TrimSpace(id))
	id = strings.TrimPrefix(id, "cn:")
	prefix, model, qualified := strings.Cut(id, "/")
	if qualified {
		id = model
	}
	entry, ok := i[id]
	if !ok && (id == "deepseek-v4.1-flash" || id == "deepseek-v4.1-flash-1214") {
		entry, ok = i["deepseek-flash"]
	}
	if !ok || qualified && (entry.Vendor == "" || vendorName(prefix) != entry.Vendor) {
		return Entry{}, false
	}
	return entry, true
}

// FetchResult 是一次取回的结果。
type FetchResult struct {
	// NotModified 表示上游回了 304，Body 为空且目录未变。
	NotModified bool
	// ETag 是本次响应的 ETag，供下次条件请求使用。
	ETag string
	// Body 是原始目录 JSON。
	Body []byte
}

// Fetcher 取回原始目录。etag 为空表示无条件请求。
//
// 做成函数类型而不是直接用 http.Client，理由与 internal/updatecheck 的同名接缝
// 一致：测试必须能不联网。
type Fetcher func(url, etag string, timeout time.Duration) (FetchResult, error)

// HTTPFetcher 返回真实实现。client 为 nil 时用 http.DefaultClient。
//
// 与 internal/updatecheck.HTTPFetcher 一样把超时施加在**单个请求**上而不是
// Client.Timeout，以免污染共享 client。
func HTTPFetcher(client *http.Client) Fetcher {
	if client == nil {
		client = http.DefaultClient
	}
	return func(url, etag string, timeout time.Duration) (FetchResult, error) {
		request, err := http.NewRequest(http.MethodGet, url, nil)
		if err != nil {
			return FetchResult{}, err
		}
		request.Header.Set("Accept", "application/json")
		request.Header.Set("User-Agent", userAgent)
		if etag != "" {
			request.Header.Set("If-None-Match", etag)
		}
		if timeout > 0 {
			ctx, cancel := context.WithTimeout(request.Context(), timeout)
			defer cancel()
			request = request.WithContext(ctx)
		}
		response, err := client.Do(request)
		if err != nil {
			return FetchResult{}, err
		}
		defer response.Body.Close()
		if response.StatusCode == http.StatusNotModified {
			// 上游确认目录未变。保留原 ETag：304 可能不带 ETag 头。
			return FetchResult{NotModified: true, ETag: etag}, nil
		}
		if response.StatusCode < 200 || response.StatusCode >= 300 {
			return FetchResult{}, &HTTPStatusError{StatusCode: response.StatusCode, URL: url}
		}
		const maxCatalogBytes = 32 << 20
		body, err := io.ReadAll(io.LimitReader(response.Body, maxCatalogBytes+1))
		if err != nil {
			return FetchResult{}, err
		}
		if len(body) > maxCatalogBytes {
			return FetchResult{}, errors.New("pricing: 目录超过 32 MiB")
		}
		return FetchResult{ETag: response.Header.Get("ETag"), Body: body}, nil
	}
}

// HTTPStatusError 表示上游返回非 2xx（与 internal/updatecheck 的同名错误同形）。
type HTTPStatusError struct {
	StatusCode int
	URL        string
}

// Error 实现 error。
func (e *HTTPStatusError) Error() string {
	return "HTTP " + strconv.Itoa(e.StatusCode) + ": " + e.URL
}

// Build 把 models.dev 的原始目录编译成价格索引，键是**小写模型 id**。
//
// 导出是为了让测试直接喂固定目录，不必联网。
func Build(parsed *canonical.Value) Index {
	index := make(Index)
	if !parsed.IsObject() {
		return index
	}
	for _, providerID := range parsed.Obj.Keys() {
		provider := parsed.Lookup(providerID)
		models := provider.Lookup("models")
		if !models.IsObject() || !matchesID(provider, providerID) {
			continue
		}
		for _, modelID := range models.Obj.Keys() {
			model := models.Lookup(modelID)
			key, vendor, ok := origin(providerID, modelID)
			if !ok || !matchesID(model, modelID) {
				continue
			}
			entry, ok := modelsDevRate(vendor, key, model)
			if !ok {
				continue
			}
			if _, seen := index[key]; !seen || vendor == providerID {
				index[key] = entry
			}
		}
	}
	return index
}

// snapshot 是一次成功取回后的只读状态。
type snapshot struct {
	index     Index
	kinds     modelkind.Catalog
	metadata  *MetadataSnapshot
	updatedAt time.Time
	payload   []byte
}

type catalogSource struct {
	url       string
	fetch     Fetcher
	etag      string
	index     Index
	nextAt    time.Time
	updatedAt time.Time
	err       error
}

// Catalog 持有内存中的价格目录，并按需在后台刷新。
//
// 并发安全。刷新**永远不在请求路径上**：Payload 只读当前快照并（必要时）踢一个
// 后台 goroutine，因此首个请求拿不到数据时得到的是"不可用"，而不是几十秒的等待。
type Catalog struct {
	models, lite catalogSource
	refreshMu    sync.Mutex
	ttl          time.Duration
	retry        time.Duration
	timeout      time.Duration
	now          func() time.Time

	mu      sync.Mutex
	snap    *snapshot
	nextAt  time.Time
	loading bool
}

// New 保留原有 models.dev 单源注入入口；nil 不发网络请求。
func New(fetch Fetcher) *Catalog {
	return NewDual(fetch, nil)
}

// NewDual 分别注入两份目录；同名模型只取 LiteLLM 的完整条目，不混拼不同来源的字段。
func NewDual(models, lite Fetcher) *Catalog {
	return &Catalog{
		models:  catalogSource{url: SourceURL, fetch: models},
		lite:    catalogSource{url: LiteLLMURL, fetch: lite},
		ttl:     DefaultTTL,
		retry:   DefaultRetry,
		timeout: DefaultTimeout,
		now:     time.Now,
	}
}

// Payload 返回当前可用的 /ui/pricing.json 载荷，以及它是否可用。
//
// 不可用只发生在**从未成功取回**时（首次启动、或一直连不上 models.dev）。此时前端
// 应当显示"无定价"而不是把成本算成 0。
//
// 已过期时踢一次后台刷新；刷新立刻返回，绝不阻塞请求（目录 4.7 MB，冷取实测数秒）。
func (c *Catalog) Payload() ([]byte, bool) {
	c.mu.Lock()
	stale := !c.now().Before(c.nextAt)
	var payload []byte
	if c.snap != nil {
		payload = c.snap.payload
	}
	c.mu.Unlock()

	if stale {
		// 后台跑：请求线程只取快照，不参与取回。
		go func() { _ = c.refreshOnce(context.Background()) }()
	}
	return payload, payload != nil
}

// ModelKinds 返回 models.dev 目录里的**模型类型索引**（与价格同一次取回构建）。
//
// 第二个返回值报告"目录是否可用"：false 表示从未成功取回过（首次启动、或一直连不上
// models.dev），此时调用方应当退回名字规则而不是放弃判定——规则层不需要网络。
//
// 返回的索引由多个请求共享，**调用方不得改写**（BuildCatalog 之后就再没有别人写过它）。
// 与 Payload 一样，本方法不会阻塞在网络上：过期时只踢一个后台刷新。
func (c *Catalog) ModelKinds() (modelkind.Catalog, bool) {
	c.mu.Lock()
	stale := !c.now().Before(c.nextAt)
	var kinds modelkind.Catalog
	if c.snap != nil {
		kinds = c.snap.kinds
	}
	c.mu.Unlock()

	if stale {
		go func() { _ = c.refreshOnce(context.Background()) }()
	}
	return kinds, kinds != nil
}

// Metadata 返回单次发布的只读目录快照；冷启动或过期时不等待网络。
func (c *Catalog) Metadata() *MetadataSnapshot {
	c.mu.Lock()
	stale := !c.now().Before(c.nextAt)
	var metadata *MetadataSnapshot
	if c.snap != nil {
		metadata = c.snap.metadata
	}
	c.mu.Unlock()
	if stale {
		go func() { _ = c.refreshOnce(context.Background()) }()
	}
	return metadata
}

// refreshOnce 是**唯一**的取回入口，并保证一次过期只触发一次真实取回。
//
// 为什么必须收在一处：取回有两条触发路径——Payload 的过期触发，与 Start 的定期循环。
// 若各自直接调 Refresh，两条路径可以同时打向上游，等于把 4.7 MB 下载两遍、并让两次
// 结果互相覆盖（先返回的那次可能把后返回的更新结果盖掉）。
//
// 只挡"同时在途"是不够的：一次过期会踢出**多个** goroutine（连着几次
// /ui/pricing.json 读就会），第一个取回成功、闸门落下之后，其余 goroutine 若直接
// 取回，就会把刚刚已经新鲜的目录再下载一遍——读几次就下载几次。因此拿到闸门后要
// 再确认一次新鲜度，不新鲜才取回。DefaultRetry 的失败退避也靠这一步生效：否则一次
// 失败会被同一批 goroutine 立刻穿透重试。
func (c *Catalog) refreshOnce(ctx context.Context) error {
	c.mu.Lock()
	if c.loading {
		c.mu.Unlock()
		return nil
	}
	if c.now().Before(c.nextAt) {
		// 目录已新鲜（别人刚取回，或失败退避尚未到期）：无需再取。
		c.mu.Unlock()
		return nil
	}
	c.loading = true
	c.mu.Unlock()

	defer func() {
		c.mu.Lock()
		c.loading = false
		c.mu.Unlock()
	}()
	return c.refresh(ctx, false)
}

// Refresh 同步取回并按需重建目录。测试直接调它；生产路径由 Payload 在后台调用。
//
// 任何失败都**不丢弃已有目录**：宁可让界面显示"X 分钟前的价格 + 更新失败"，也不要
// 让成本读数悄悄变成 0 或消失。
func (c *Catalog) Refresh(ctx context.Context) error {
	return c.refresh(ctx, true)
}

// 慢源不阻塞另一来源发布。只替换对应来源，不在已发布的只读映射上修改。
func (c *Catalog) refresh(ctx context.Context, force bool) error {
	c.refreshMu.Lock()
	defer c.refreshMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	type result struct {
		source *catalogSource
		data   FetchResult
		err    error
	}
	sources := []*catalogSource{&c.models, &c.lite}
	results := make(chan result, len(sources))
	pending := 0
	for _, src := range sources {
		if src.fetch == nil || (!force && c.now().Before(src.nextAt)) {
			continue
		}
		pending++
		go func() { data, err := src.fetch(src.url, src.etag, c.timeout); results <- result{src, data, err} }()
	}
	if c.models.fetch == nil && c.lite.fetch == nil {
		return errors.New("pricing: 未配置价格来源")
	}
	if pending == 0 {
		return nil
	}
	for range pending {
		r := <-results
		src := r.source
		c.mu.Lock()
		var next snapshot
		if c.snap != nil {
			next = *c.snap
		}
		c.mu.Unlock()
		src.err = r.err
		if src.err == nil {
			src.err = src.accept(r.data, &next, c.now())
		}
		src.nextAt = c.now().Add(c.ttl)
		if src.err != nil {
			src.nextAt = c.now().Add(c.retry)
		}
		next.index = make(Index, len(c.models.index)+len(c.lite.index))
		maps.Copy(next.index, c.models.index)
		maps.Copy(next.index, c.lite.index)
		next.updatedAt = c.models.updatedAt
		if c.lite.updatedAt.After(next.updatedAt) {
			next.updatedAt = c.lite.updatedAt
		}
		if len(next.index) > 0 {
			source := SourceURL
			if len(c.lite.index) > 0 {
				source = LiteLLMURL
			}
			next.payload = render(next.index, source, next.updatedAt, errors.Join(c.models.err, c.lite.err))
		}
		c.mu.Lock()
		c.snap = &next
		c.nextAt = src.nextAt
		for _, s := range sources {
			if s.fetch != nil && s.nextAt.Before(c.nextAt) {
				c.nextAt = s.nextAt
			}
		}
		c.mu.Unlock()
	}
	return errors.Join(c.models.err, c.lite.err)
}

func (s *catalogSource) accept(result FetchResult, next *snapshot, now time.Time) error {
	if result.NotModified {
		if s.index == nil {
			return errors.New("pricing: 收到 304 但本地没有该来源目录")
		}
		return nil
	}
	parsed, err := canonical.Parse(result.Body)
	if err != nil {
		return err
	}
	var index Index
	if s.url == LiteLLMURL {
		index = BuildLiteLLM(parsed)
	} else {
		index = Build(parsed)
		// 即使原厂价格为空，也可保留首次获取的分类证据，失败不更换已有目录。
		meta := buildMetadata(parsed)
		if len(meta.entries) > 0 && (len(index) > 0 || next.metadata == nil) {
			next.metadata = meta
			next.kinds = modelkind.BuildCatalog(parsed)
		}
	}
	if len(index) == 0 {
		return errors.New("pricing: 目录里没有可用的原厂价格")
	}
	s.index, s.etag, s.updatedAt = index, result.ETag, now
	return nil
}

// encoding/json 对 map 键排序，使同一份快照的 ETag 可复现。
func render(index Index, source string, updatedAt time.Time, lastErr error) []byte {
	var message *string
	if lastErr != nil {
		text := lastErr.Error()
		message = &text
	}
	payload, _ := json.Marshal(struct {
		Version   int     `json:"version"`
		Source    string  `json:"source"`
		UpdatedAt string  `json:"updated_at"`
		Error     *string `json:"error"`
		Models    Index   `json:"models"`
	}{DocumentVersion, source, updatedAt.UTC().Format(time.RFC3339), message, index})
	return payload
}

// Start 起一个后台循环按 TTL 定期刷新目录，并立刻做一次预热取回。
//
// 用户要求"缓存可以，但是需要定期更新"，因此刷新**不依赖有人打开界面**：进程启动后
// 就取一次，此后每 TTL 复验一次（条件请求命中时是 304）。
//
// 返回的 stop 函数停掉循环并等它退出；它与 App.Close 一样必须被调用，否则进程退出
// 前会有一个 goroutine 持有 HTTP 连接。
//
// 预热与复验都用 Refresh，因此失败不会清空已有目录；预热失败仅仅是首次请求回 503。
func (c *Catalog) Start() (stop func()) {
	if c.models.fetch == nil && c.lite.fetch == nil {
		return func() {}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})

	go func() {
		defer close(done)
		// 预热：失败不致命，界面会显示"无定价"，下一轮 TTL 后再试。
		_ = c.refreshOnce(ctx)
		ticker := time.NewTicker(min(c.retry, c.ttl))
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				// 走 refreshOnce 而不是 Refresh：若此刻恰好有一次过期触发的后台取回
				// 在途，这一轮就跳过，避免两路同时下载 4.7 MB。
				_ = c.refreshOnce(ctx)
			}
		}
	}()

	return func() {
		cancel()
		<-done
	}
}
