package metrics

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Sparrived/auto-model-key-router/internal/canonical"
	"github.com/Sparrived/auto-model-key-router/internal/generation"
	"github.com/Sparrived/auto-model-key-router/internal/pricing"
	// 纯 Go 的 SQLite 实现：不依赖 CGO，静态二进制在精简镜像里也能跑。
	// 参照实现用 Python 标准库的 sqlite3（同样是嵌入的 C 库），这里换成
	// modernc 版本；两者操作同一份文件格式，实测 schema、strftime 与整数除法
	// 语义一致。
	_ "modernc.org/sqlite"
)

// pragmaDSN 是连接参数里的 PRAGMA 设置，对应 _configure_connection。
//
// modernc.org/sqlite 在每个新连接上执行 _pragma 里的语句，因此连接池扩容后的
// 新连接也带着同样的设置（实测 4 条连接全部生效）。synchronous、busy_timeout、
// temp_store 与 cache_size 都是**连接级**的，必须走这里；journal_mode=WAL 是
// **持久化**在库文件上的，但一并写上可以让只读打开旧库时也能切到 WAL。
// temp_store=MEMORY 与 16 MiB cache_size 让大窗口 GROUP BY / 排序临时表驻留内存，
// 避免聚合扫描时频繁落盘。
const pragmaDSN = "_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)&_pragma=temp_store(MEMORY)&_pragma=cache_size(-16384)"

// readerConns 是读连接池上限。
//
// ponytail: 参照实现只有**一条** `sqlite3.connect(check_same_thread=False)` 连接，
// 所有操作（含查询）都排在 asyncio.Lock + threading.Lock 后面串行执行。Go 侧改成
// 「一条写连接 + 一个读连接池」，这是**有意的偏离**：management API 的 /metrics
// 在 16 万行库上要跑好几秒，串行会让所有写入一起饿死。WAL 允许多读单写，语义上
// 与参照实现等价（每条记录仍是一次原子 INSERT，查询看到的是某个提交点的一致快照），
// 且不需要读锁。升级路径：若日后发现读到的快照与 Python 不完全可比，把
// SetMaxOpenConns 调成 1 即可退回串行语义。
const readerConns = 4

// nowBeijing 可被测试替换，对应测试里 monkeypatch metrics_module._now_beijing。
var nowBeijing = func() time.Time { return time.Now().In(beijingTZ) }

// SetNowForTest 替换包内时钟并返回还原函数；仅供测试使用。
//
// 这是给**别的包**留的测试缝隙：包内测试直接改 nowBeijing 就够了，但跨包测试
// 改不了未导出的变量，需要能先把时钟钉在一个固定时刻再断言（历史上对应参照
// 实现测试对 metrics_module._now_beijing 的 monkeypatch）。不改动任何生产路径。
func SetNowForTest(now func() time.Time) (restore func()) {
	previous := nowBeijing
	nowBeijing = now
	return func() { nowBeijing = previous }
}

// Store 对应 metrics.py 的 MetricsStore。
//
// 请求指标写操作由 writeMu 串行化：SQLite 同一时刻只允许一个写事务，串行化把
// SQLITE_BUSY 重试变成不可能发生，也让「写入顺序 == id 顺序」这一隐含假设成立
// （request_history 的 before_id 分页依赖它）。
type Store struct {
	prices  atomic.Pointer[pricing.Catalog]
	path    string
	readDB  *sql.DB
	writeDB *sql.DB

	writeMu sync.Mutex
	stateMu sync.Mutex

	// 写入热路径的预编译语句，仅在 writeMu 保护的单连接 writeDB 上使用。
	stmtInsertMetric     *sql.Stmt
	stmtInsertWorkspace  *sql.Stmt
	stmtInsertAccessKey  *sql.Stmt
	stmtInsertSource     *sql.Stmt
	stmtInsertShape      *sql.Stmt
	stmtInsertGeneration *sql.Stmt
	stmtInsertQuota      *sql.Stmt
	stmtInsertMedia      *sql.Stmt

	startedAt time.Time
	active    int
	closed    bool
	onRecord  func()
}

// RecordParams 是 record() 的参数（metrics.py:143）。
//
// 用指针表达 Python 的可选参数（status_code / provider_id / pool_name /
// upstream_model_id），因为空字符串是有效取值，不能与 None 混同。
//
// Workspace 是**有意增补**的字段（参照实现没有工作空间）：它不落在
// request_metrics 里，而是写进 request_workspace 旁挂表。空串表示「没有归属」——
// 写入方不写旁挂表，该行因此不会被任何工作空间统计到（升级前的历史行同样如此）。
type RecordParams struct {
	ModelID          string
	KeyName          string
	StatusCode       *int64
	Usage            *canonical.Value
	Generation       generation.Sample
	WorkerTierReport string
	Retried          bool
	Failed           bool
	EmptyOutput      bool
	DurationMS       int64
	FirstTokenMS     int64
	RequestedModelID *string
	CallerType       string
	ProviderID       *string
	PoolName         *string
	UpstreamModelID  *string
	Workspace        string
	// AccessKeyID 是发起本次请求的访问密钥的 key_id（配置里的稳定标识符）。
	//
	// 空串表示这次请求不出自访问密钥（完整权限、工作空间推理凭据，以及所有历史写入
	// 路径）。它不落 request_metrics 的列，而是单独进 request_access_key 旁挂表，
	// 理由见 schema.go。
	//
	// 与 Workspace **互不排斥**：访问密钥照常带工作空间头，两者会各写各的旁挂表。
	AccessKeyID string
	// ClientAddr 是发起本次请求的客户端地址（入站请求的 RemoteAddr，host:port）。
	//
	// 空串表示这次写入没有来源可记（历史路径、不走 HTTP 的写入路径，以及测试里的
	// 最小参数）。它不落 request_metrics 的列，而是进 request_source 旁挂表，
	// 理由见 schema.go。
	ClientAddr string
	// UserAgent 是入站请求的 User-Agent，与 ClientAddr 同表；允许为空。
	UserAgent string
	// Stream / APIFormat / ReasoningEffort 描述这次请求的形态（是否流式、哪条 API 路径、
	// 最终生效的推理强度）。
	//
	// APIFormat 空串表示这次写入没有形态可记（历史路径、不走 HTTP 的写入路径，以及测试
	// 里的最小参数），此时不写 request_shape 旁挂表；Stream 与 ReasoningEffort 只在写
	// 那张表时有意义。三者都不落 request_metrics 的列，理由见 schema.go。
	Stream          bool
	APIFormat       string
	ReasoningEffort string
	// 媒体适配观测字段（写入 request_media 旁挂表；MediaAdapter 与 UpstreamPath 均为空时不写）。
	MediaDownstreamPath string
	UpstreamPath        string
	UpstreamStatus      *int64
	MediaAdapter        string
	MediaProfile        string
	ErrorStage          string
	MediaDownloadMS     int64
	MediaTaskID         string
	CredentialName      string
	// 仅接受代理端生成的端点和凭据指纹，不写入原始地址或密钥。
	QuotaEndpoint   string
	QuotaCredential string
}

// Open 打开（必要时创建）指标库，对应 MetricsStore.__init__。
//
// 空目录会被创建，与 `parent.mkdir(parents=True, exist_ok=True)` 一致。
func Open(databasePath string) (*Store, error) {
	path := filepath.Clean(databasePath)
	// Python 的 `if self.database_path.parent != Path("")`：只有相对路径带目录
	// 部分（或绝对路径）时才建目录。
	if dir := filepath.Dir(path); dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
	}

	store := &Store{path: path, startedAt: nowBeijing()}
	readDB, err := sql.Open("sqlite", path+"?"+pragmaDSN)
	if err != nil {
		return nil, err
	}
	readDB.SetMaxOpenConns(readerConns)
	writeDB, err := sql.Open("sqlite", path+"?"+pragmaDSN)
	if err != nil {
		readDB.Close()
		return nil, err
	}
	writeDB.SetMaxOpenConns(1)
	store.readDB = readDB
	store.writeDB = writeDB

	if err := store.initSchema(); err != nil {
		store.Close()
		return nil, err
	}
	return store, nil
}

// Path 返回库文件路径，对应用于 snapshot 的 database_path。
func (s *Store) Path() string { return s.path }

// StartedAt 返回进程内该 store 的创建时间，对应 _started_at。
func (s *Store) StartedAt() time.Time { return s.startedAt }

// SetOnRecord 注册写后回调，对应 on_record。
//
// ponytail: 参照实现是 `Callable[[], Awaitable[None]]`，await 之后才从 record()
// 返回。Go 侧只保留同步回调：它的唯一用途是唤醒 SSE 广播循环（app.py:134），
// 而那是个"丢一次也无所谓"的唤醒信号。升级路径：真需要背压时改成带 context 的
// 异步接口，由调用方决定是否等待。
func (s *Store) SetOnRecord(callback func()) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	s.onRecord = callback
}

// AcquireActive 对应 acquire_active。
func (s *Store) AcquireActive() {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	s.active++
}

// ReleaseActive 对应 release_active：下限钳到 0，因为租约可能在异常路径上多释放。
func (s *Store) ReleaseActive() {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.active > 0 {
		s.active--
	}
}

// ActiveCount 对应 active_count。
func (s *Store) ActiveCount() int {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return s.active
}

// Close 对应 close()。
//
// 未移植 asyncio.shield：参照实现用它保证「await 被取消时工作线程仍跑完再抛」，
// 因为共享的 sqlite 连接不能被 close() 抢走。Go 侧没有可取消的协程切换到工作
// 线程这一层——写锁 + 连接池天然给出同样的安全性（Close 拿到 writeMu 时不会
// 有在途写）。这是刻意的省略，不是遗漏。
func (s *Store) Close() error {
	s.stateMu.Lock()
	if s.closed {
		s.stateMu.Unlock()
		return nil
	}
	s.closed = true
	s.stateMu.Unlock()

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	var firstErr error
	for _, stmt := range []*sql.Stmt{
		s.stmtInsertMetric,
		s.stmtInsertWorkspace,
		s.stmtInsertAccessKey,
		s.stmtInsertSource,
		s.stmtInsertShape,
		s.stmtInsertGeneration,
		s.stmtInsertQuota,
		s.stmtInsertMedia,
	} {
		if stmt != nil {
			if err := stmt.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	s.stmtInsertMetric = nil
	s.stmtInsertWorkspace = nil
	s.stmtInsertAccessKey = nil
	s.stmtInsertSource = nil
	s.stmtInsertShape = nil
	s.stmtInsertGeneration = nil
	s.stmtInsertQuota = nil
	s.stmtInsertMedia = nil
	if s.writeDB != nil {
		if err := s.writeDB.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if s.readDB != nil {
		if err := s.readDB.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// initSchema 对应 _init_schema（metrics.py:885）。
//
// 全部语句在**一个**写锁里执行，最后不显式 BEGIN/COMMIT：DDL 与 UPDATE 各自
// 自动提交，与 Python 的隐式事务 + 最后 commit() 效果相同（Python 的 sqlite3
// 在 DDL 前会隐式提交，本来也不是一个原子事务）。
func (s *Store) initSchema() error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if _, err := s.writeDB.Exec(createTableSQL); err != nil {
		return err
	}
	// 列升级与两条回填交错执行，顺序照抄 metrics.py:912-919。
	for _, upgrade := range columnUpgrades {
		if err := s.ensureColumn(upgrade.Name, upgrade.Definition); err != nil {
			return err
		}
		switch upgrade.Name {
		case "caller_type":
			if _, err := s.writeDB.Exec(backfillStatements[0]); err != nil {
				return err
			}
		case "requested_model_id":
			if _, err := s.writeDB.Exec(backfillStatements[1]); err != nil {
				return err
			}
		}
	}
	for _, statement := range createIndexStatements {
		if _, err := s.writeDB.Exec(statement); err != nil {
			return err
		}
	}
	// 工作空间旁挂表（本包唯一有意新增的库对象，理由见 schema.go）。
	// 放在索引之后：它不触碰 request_metrics 的任何既有对象，顺序对旧库升级无影响，
	// 新建库与旧库升级因此得到同一份结构。
	if _, err := s.writeDB.Exec(createWorkspaceTableSQL); err != nil {
		return err
	}
	// 它的查找索引（理由见 schema.go）：/ui 读数按工作空间多值筛选时先按 workspace 选行。
	if _, err := s.writeDB.Exec(createWorkspaceIndexSQL); err != nil {
		return err
	}
	// 访问密钥旁挂表（理由见 schema.go）。与工作空间旁挂表同一位置：只在
	// sqlite_master 里多一条新表条目，request_metrics 自身逐字节不变。
	if _, err := s.writeDB.Exec(createAccessKeyTableSQL); err != nil {
		return err
	}
	// 它的查找索引（理由见 schema.go）：看板按 access_key_id 过滤，没索引就是全表扫。
	if _, err := s.writeDB.Exec(createAccessKeyIndexSQL); err != nil {
		return err
	}
	// 请求来源旁挂表（理由见 schema.go）。与另外两张旁挂表同一位置：只在
	// sqlite_master 里多一条新表条目，request_metrics 自身逐字节不变。
	//
	// 它只按 request_id 一对一 JOIN、从不按自己的列选行，因此不需要自己的索引
	// （request_workspace 那条索引是为「按空间筛选」补的，这张表没有那种访问模式）。
	if _, err := s.writeDB.Exec(createRequestSourceTableSQL); err != nil {
		return err
	}
	// 请求形态旁挂表（理由见 schema.go）。同样按 request_id 一对一 JOIN，不需要索引。
	if _, err := s.writeDB.Exec(createRequestShapeTableSQL); err != nil {
		return err
	}
	if err := s.initRequestGeneration(); err != nil {
		return err
	}
	if _, err := s.writeDB.Exec(createEmptyOutputSQL); err != nil {
		return err
	}
	if _, err := s.writeDB.Exec(createRequestBillingSQL); err != nil {
		return err
	}
	if _, err := s.writeDB.Exec(createRequestMediaSQL); err != nil {
		return err
	}
	if err := s.initQuotaSamples(); err != nil {
		return err
	}
	if _, err := s.writeDB.Exec(createRequestQuotaSQL); err != nil {
		return err
	}
	if err := s.initCPAUsage(); err != nil {
		return err
	}
	if err := s.initQuotaAnalysis(); err != nil {
		return err
	}
	return s.prepareWriteStatements()
}

// prepareWriteStatements 预编译单次 Record 热路径用到的 INSERT 语句，避免每条请求
// 重复解析 SQL。必须在 initSchema 建表完成后、writeMu 锁内调用。
func (s *Store) prepareWriteStatements() error {
	specs := []struct {
		target **sql.Stmt
		query  string
	}{
		{&s.stmtInsertMetric, insertSQL},
		{&s.stmtInsertWorkspace, insertWorkspaceSQL},
		{&s.stmtInsertAccessKey, insertAccessKeySQL},
		{&s.stmtInsertSource, insertRequestSourceSQL},
		{&s.stmtInsertShape, insertRequestShapeSQL},
		{&s.stmtInsertGeneration, insertRequestGenerationSQL},
		{&s.stmtInsertQuota, insertRequestQuotaSQL},
		{&s.stmtInsertMedia, insertRequestMediaSQL},
	}
	for _, spec := range specs {
		stmt, err := s.writeDB.Prepare(spec.query)
		if err != nil {
			return err
		}
		*spec.target = stmt
	}
	return nil
}

// ensureColumn 对应 _ensure_column（metrics.py:951）。
func (s *Store) ensureColumn(name, definition string) error {
	rows, err := s.writeDB.Query("PRAGMA table_info(request_metrics)")
	if err != nil {
		return err
	}
	exists := false
	for rows.Next() {
		var (
			cid        int64
			columnName string
			columnType string
			notNull    int64
			defaultVal sql.NullString
			pk         int64
		)
		if err := rows.Scan(&cid, &columnName, &columnType, &notNull, &defaultVal, &pk); err != nil {
			rows.Close()
			return err
		}
		if columnName == name {
			exists = true
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if exists {
		return nil
	}
	// 标识符来自本文件的常量表，不来自用户输入，因此不存在注入面。
	_, err = s.writeDB.Exec("ALTER TABLE request_metrics ADD COLUMN " + name + " " + definition)
	return err
}

// Record 对应 record()（metrics.py:143）。
func (s *Store) Record(params RecordParams) error {
	usage := normalizeUsage(params.Usage)
	requestModelID := params.ModelID
	if params.RequestedModelID != nil && *params.RequestedModelID != "" {
		requestModelID = *params.RequestedModelID
	}
	callerType := "local"
	// 白名单：不在列的取值会被静默改写成 local（那是权限最高的一档）。新增档位时
	// **必须**同步这里与 schema.go 的回填合法值表，漏一档会让看板把受限流量显示成
	// 主凭据流量。
	if params.CallerType == "local" || params.CallerType == "workspace" || params.CallerType == "access_key" {
		callerType = params.CallerType
	}
	failure := params.Failed || params.StatusCode == nil || *params.StatusCode >= 400

	s.writeMu.Lock()
	err := s.recordSync(params, usage, requestModelID, callerType, failure)
	s.writeMu.Unlock()
	if err != nil {
		return err
	}

	s.stateMu.Lock()
	callback := s.onRecord
	s.stateMu.Unlock()
	if callback != nil {
		callback()
	}
	return nil
}

// recordSync 对应 _record_sync（metrics.py:183）。
func (s *Store) recordSync(
	params RecordParams,
	usage Usage,
	requestModelID, callerType string,
	failure bool,
) error {
	if s.stmtInsertMetric == nil {
		return sql.ErrConnDone
	}
	success := int64(1)
	if failure {
		success = 0
	}
	retried := int64(0)
	if params.Retried {
		retried = 1
	}
	// Python 用 max(x, 0) 钳住负数：上游可能报负的耗时。
	firstTokenMS := params.FirstTokenMS
	if firstTokenMS < 0 {
		firstTokenMS = 0
	}
	durationMS := params.DurationMS
	if durationMS < 0 {
		durationMS = 0
	}
	hasQuota := params.QuotaEndpoint != "" || params.QuotaCredential != ""
	emptyOutput := params.EmptyOutput && !failure
	billing := billingFromUsage(params.Usage)
	if failure {
		billing.Images = nil
		billing.VideoSeconds = nil
	}
	storedBilling := billing.storedWithReport(params.WorkerTierReport)
	hasSideTables := storedBilling != nil || emptyOutput || hasQuota || params.Workspace != "" || params.AccessKeyID != "" ||
		params.ClientAddr != "" || params.APIFormat != "" || params.MediaAdapter != "" || params.UpstreamPath != ""

	now := nowBeijing()
	metricArgs := []any{
		// 必须走 formatISO：直接 .Format("2006-01-02T15:04:05") 会**丢掉微秒**，
		// 而 Python 的 isoformat() 在有微秒时保留 6 位。丢微秒不只是精度问题：
		// 同一秒内的多条记录会变成同一个 created_at 字符串，使字典序窗口边界
		// （created_at <= now）把本该排除的记录算进来。
		formatISO(now),
		callerType,
		params.ModelID,
		requestModelID,
		nullableParam(params.ProviderID),
		nullableParam(params.PoolName),
		nullableParam(params.UpstreamModelID),
		params.KeyName,
		nullableParam(params.StatusCode),
		success,
		retried,
		usage.PromptTokens,
		usage.CompletionTokens,
		usage.TotalTokens,
		usage.CachedTokens,
		usage.CacheCreationInputTokens,
		usage.CacheReadInputTokens,
		firstTokenMS,
		durationMS,
	}

	// 不涉及旁挂表时只需一次单语句写入（本身即单 WAL 事务），省去显式 BEGIN/COMMIT 往返。
	if !hasSideTables {
		_, err := s.stmtInsertMetric.Exec(metricArgs...)
		return err
	}

	// 主表与旁挂表放进**同一个事务**提交：
	//   1. 把多次 WAL 提交压成 1 次，显著降低高并发下的 writeMu 持有时间；
	//   2. 保证主行与归属/来源/形态旁挂行原子落盘，异常退出不会留下半残记录。
	tx, err := s.writeDB.Begin()
	if err != nil {
		return err
	}
	defer func() {
		if tx != nil {
			_ = tx.Rollback()
		}
	}()

	result, err := tx.Stmt(s.stmtInsertMetric).Exec(metricArgs...)
	if err != nil {
		return err
	}
	requestID, err := result.LastInsertId()
	if err != nil {
		return err
	}
	if storedBilling != nil {
		if _, err := tx.Exec(`INSERT INTO request_billing (request_id,billing_details) VALUES (?,?)`, requestID, storedBilling); err != nil {
			return err
		}
	}
	if emptyOutput {
		if _, err := tx.Exec(`INSERT INTO request_empty_output (request_id) VALUES (?)`, requestID); err != nil {
			return err
		}
	}
	// 没有归属就不写：历史行与不走 proxy 的写入路径都不会凭空获得一个工作空间。
	if params.Workspace != "" {
		if _, err := tx.Stmt(s.stmtInsertWorkspace).Exec(requestID, params.Workspace); err != nil {
			return err
		}
	}
	// 同理：非访问密钥的请求不会凭空获得一个访问密钥归属。
	if params.AccessKeyID != "" {
		if _, err := tx.Stmt(s.stmtInsertAccessKey).Exec(requestID, params.AccessKeyID); err != nil {
			return err
		}
	}
	// 同理：没有来源地址的行不写来源旁挂表。user_agent 为空时写 NULL 而不是
	// 空串，让「没带这个头」在库里只有一种表示。
	if params.ClientAddr != "" {
		if _, err := tx.Stmt(s.stmtInsertSource).Exec(
			requestID, params.ClientAddr, nullableText(params.UserAgent)); err != nil {
			return err
		}
	}
	// 同理：没有 API 格式的行不写形态旁挂表（无从判断它是流式还是别的）。
	// 流式与否存 0/1 整数：SQLite 没有布尔类型，与 success / retried 同一约定。
	if params.APIFormat != "" {
		stream := int64(0)
		if params.Stream {
			stream = 1
		}
		if _, err := tx.Stmt(s.stmtInsertShape).Exec(
			requestID, stream, params.APIFormat,
			nullableText(params.ReasoningEffort)); err != nil {
			return err
		}
		if !failure && !emptyOutput {
			if err := s.recordGeneration(tx, requestID, params, usage.CompletionTokens); err != nil {
				return err
			}
		}
	}
	if hasQuota {
		if _, err := tx.Stmt(s.stmtInsertQuota).Exec(requestID, now.Unix(),
			nullableText(params.QuotaEndpoint), nullableText(params.QuotaCredential)); err != nil {
			return err
		}
	}
	if params.MediaAdapter != "" || params.UpstreamPath != "" {
		downstreamPath := params.MediaDownstreamPath
		if downstreamPath == "" {
			downstreamPath = params.APIFormat
		}
		adapted := int64(0)
		if params.MediaAdapter != "" {
			adapted = 1
		}
		if _, err := tx.Stmt(s.stmtInsertMedia).Exec(
			requestID, downstreamPath, nullableText(params.UpstreamPath), nullableParam(params.UpstreamStatus),
			nullableText(params.MediaAdapter), nullableText(params.MediaProfile), adapted,
			nullableText(params.ErrorStage), params.MediaDownloadMS, nullableText(params.MediaTaskID),
			nullableText(params.CredentialName)); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	tx = nil
	return nil
}

// nullableText 把空串写成 SQL NULL，非空原样写入。
func nullableText(value string) any {
	if value == "" {
		return nil
	}
	return value
}

// nullableParam 把可选参数转成驱动可接受的 nil/值。
func nullableParam[T any](value *T) any {
	if value == nil {
		return nil
	}
	return *value
}

// Snapshot 对应 snapshot()（metrics.py:247）。
//
// since 优先于 hours：两者都给时忽略 hours 算出的窗口起点（但 window.hours 仍
// 原样回显）。
func (s *Store) Snapshot(hours *float64, since *time.Time) (*canonical.Value, error) {
	now := nowBeijing()
	// /metrics 永远是全实例读数：这里**不过滤**（过滤能力只对本项目自有的 /ui 读数
	// 开放，见 filteredmetrics.go）。
	return s.snapshotSync(hours, since, now, Dimensions{})
}

// snapshotSync 对应 _snapshot_sync（metrics.py:680）。
//
// dims 有任一维度非空时，全部分组、总量与 rate 窗口都收窄到这组条件（维度内 OR、维度间
// AND，见 dimensions.go）；全部为空时与参照实现逐字节同形（/metrics 走的就是零值）。
func (s *Store) snapshotSync(
	hours *float64,
	since *time.Time,
	now time.Time,
	dims Dimensions,
) (*canonical.Value, error) {
	var sinceStr *string
	if since != nil {
		value := formatISO(*since)
		sinceStr = &value
	} else if hours != nil {
		value := formatISO(addHours(now, *hours))
		sinceStr = &value
	}

	untilStr := formatISO(now)
	// 窗口内的 9 个分组由一次最细粒度扫描上卷得到（见 rollup.go 的成本说明）：
	// 归属维度只统计三个归属列全非空、未归属统计其余的行，这两种互补口径都在
	// 那一层表达，这里不再逐个拼 WHERE。
	groups, err := s.snapshotRollup(sinceStr, &untilStr, dims)
	if err != nil {
		return nil, err
	}
	totalStats := groups.total.get(dimKey{})

	rateStart := formatISO(addSeconds(now, RateWindowSeconds))
	// rate 窗口只有几分钟，行数极少；这里继续用参照实现的 queryStats，一分钱不省，
	// 但让那份实现留在链路上（它也是上卷结果的对照物）。过滤条件必须一并带上，
	// 否则 current_rpm / current_tpm 会是全实例的数——那不是「这组条件下的读数」。
	recent, err := s.queryStats(nil, &rateStart, &untilStr, true, dims)
	if err != nil {
		return nil, err
	}
	recentStats := recent.get(dimKey{})

	// 即使窗口内没有该档流量也要出现这些键，前端据此渲染固定分组。
	//
	// visitor 档已随访客模式删除，新增 access_key 档（访问密钥的流量）。保留 local 与
	// workspace：三档分别对应主凭据、工作空间推理凭据与访问密钥。
	groups.callerTypes.setDefault(dimKey{N: 1, A: "local"})
	groups.callerTypes.setDefault(dimKey{N: 1, A: "workspace"})
	groups.callerTypes.setDefault(dimKey{N: 1, A: "access_key"})

	// active_requests 刻意保持**全局**：它是进程内的在途请求数（AcquireActive /
	// ReleaseActive 计数），不挂在任何一行指标上，因此按访问密钥过滤时也给同一个数。
	// 这是这份读数里唯一的全局量——不是漏了过滤，而是它按定义无法按 key 拆分。
	return canonical.NewObjectOf(
		canonical.ObjectPair{Key: "count_semantics", Value: canonical.NewString(CountSemantics)},
		canonical.ObjectPair{Key: "window", Value: canonical.NewObjectOf(
			canonical.ObjectPair{Key: "from", Value: nullableStringValue(sinceStr)},
			canonical.ObjectPair{Key: "to", Value: canonical.NewString(untilStr)},
			canonical.ObjectPair{Key: "hours", Value: hoursValue(hours)},
		)},
		canonical.ObjectPair{Key: "started_at", Value: canonical.NewString(formatISO(s.startedAt))},
		canonical.ObjectPair{Key: "database_path", Value: canonical.NewString(s.path)},
		canonical.ObjectPair{Key: "rate_window_seconds", Value: canonical.NewIntValue(RateWindowSeconds)},
		canonical.ObjectPair{Key: "current_rpm", Value: canonical.NewIntValue(recentStats.Requests)},
		canonical.ObjectPair{Key: "current_tpm", Value: canonical.NewIntValue(recentStats.TotalTokens)},
		canonical.ObjectPair{Key: "router_status", Value: canonical.NewString(routerStatus(recentStats))},
		canonical.ObjectPair{Key: "active_requests", Value: canonical.NewIntValue(int64(s.ActiveCount()))},
		canonical.ObjectPair{Key: "total", Value: totalStats.dict()},
		canonical.ObjectPair{Key: "caller_types", Value: flatStats(groups.callerTypes)},
		canonical.ObjectPair{Key: "models", Value: flatStats(groups.models)},
		canonical.ObjectPair{Key: "requested_models", Value: flatStats(groups.requestedModels)},
		canonical.ObjectPair{Key: "model_requested_models", Value: nestedStats(groups.modelRequested)},
		canonical.ObjectPair{Key: "keys", Value: nestedStats(groups.keys)},
		canonical.ObjectPair{Key: "providers", Value: flatStats(groups.providers)},
		canonical.ObjectPair{Key: "provider_pools", Value: nestedStats(groups.providerPools)},
		canonical.ObjectPair{Key: "upstream_models", Value: flatStats(groups.upstreamModels)},
		canonical.ObjectPair{Key: "unattributed", Value: groups.unattributed.get(dimKey{}).dict()},
	), nil
}

// nullableStringValue 渲染可选字符串为 JSON null 或字符串。
func nullableStringValue(value *string) *canonical.Value {
	if value == nil {
		return canonical.NewNull()
	}
	return canonical.NewString(*value)
}

// KeyStats 对应 key_stats()（metrics.py:252）。
func (s *Store) KeyStats(modelID, keyName string, hours *float64) (*canonical.Value, error) {
	return s.keyStatsSync(modelID, keyName, hours)
}

// keyStatsSync 对应 _key_stats_sync（metrics.py:557）。
func (s *Store) keyStatsSync(modelID, keyName string, hours *float64) (*canonical.Value, error) {
	now := nowBeijing()
	var since *string
	if hours != nil {
		if *hours == 0 {
			// 零小时窗口是"显式为空"：用未来时间戳，避免时钟精度或回拨让刚写入
			// 的记录落进窗口（metrics.py:567 的原注释）。
			value := formatISO(maxBeijing)
			since = &value
		} else {
			value := formatISO(addHours(now, *hours))
			since = &value
		}
	}

	stats, err := s.queryKeyStats(modelID, keyName, since)
	if err != nil {
		return nil, err
	}
	rateSince := formatISO(addSeconds(now, RateWindowSeconds))
	rateStats, err := s.queryKeyStats(modelID, keyName, &rateSince)
	if err != nil {
		return nil, err
	}

	whereParts := []string{"model_id = ?", "key_name = ?"}
	params := []any{modelID, keyName}
	if since != nil {
		whereParts = append(whereParts, "created_at >= ?")
		params = append(params, *since)
	}
	whereSQL := strings.Join(whereParts, " AND ")
	rows, err := s.db().Query(
		"SELECT created_at, status_code, success, retried,\n"+
			"                   prompt_tokens, completion_tokens, total_tokens,\n"+
			"                   cached_tokens, first_token_ms, duration_ms,\n"+
			"                   EXISTS(SELECT 1 FROM request_empty_output WHERE request_id = request_metrics.id)\n"+
			"            FROM request_metrics\n"+
			"            WHERE "+whereSQL+"\n"+
			"            ORDER BY id DESC LIMIT 50",
		params...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	recent := canonical.NewArray()
	for rows.Next() {
		var (
			createdAt                         string
			statusCode                        sql.NullInt64
			success, retried                  int64
			prompt, completion, total, cached int64
			firstToken, duration              int64
			emptyOutput                       bool
		)
		if err := rows.Scan(
			&createdAt, &statusCode, &success, &retried,
			&prompt, &completion, &total, &cached, &firstToken, &duration, &emptyOutput,
		); err != nil {
			return nil, err
		}
		// 注意：这里的 success / retried 是**整数**，与 request_history 的
		// items 不同（后者过 bool()）。照抄 metrics.py:609-610。
		item := canonical.NewObjectOf(
			canonical.ObjectPair{Key: "created_at", Value: canonical.NewString(createdAt)},
			canonical.ObjectPair{Key: "status_code", Value: nullableInt(statusCode)},
			canonical.ObjectPair{Key: "success", Value: canonical.NewIntValue(success)},
			canonical.ObjectPair{Key: "retried", Value: canonical.NewIntValue(retried)},
			canonical.ObjectPair{Key: "prompt_tokens", Value: canonical.NewIntValue(prompt)},
			canonical.ObjectPair{Key: "completion_tokens", Value: canonical.NewIntValue(completion)},
			canonical.ObjectPair{Key: "total_tokens", Value: canonical.NewIntValue(total)},
			canonical.ObjectPair{Key: "cached_tokens", Value: canonical.NewIntValue(cached)},
			canonical.ObjectPair{Key: "first_token_ms", Value: canonical.NewIntValue(firstToken)},
			canonical.ObjectPair{Key: "duration_ms", Value: canonical.NewIntValue(duration)},
		)
		markEmptyOutput(item, success, emptyOutput)
		recent.Arr = append(recent.Arr, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return canonical.NewObjectOf(
		canonical.ObjectPair{Key: "model_id", Value: canonical.NewString(modelID)},
		canonical.ObjectPair{Key: "key_name", Value: canonical.NewString(keyName)},
		canonical.ObjectPair{Key: "stats", Value: stats.dict()},
		canonical.ObjectPair{Key: "current_rpm", Value: canonical.NewIntValue(rateStats.Requests)},
		canonical.ObjectPair{Key: "current_tpm", Value: canonical.NewIntValue(rateStats.TotalTokens)},
		canonical.ObjectPair{Key: "recent_requests", Value: recent},
	), nil
}

// queryKeyStats 对应 _query_key_stats（metrics.py:622）。
func (s *Store) queryKeyStats(modelID, keyName string, sinceCreatedAt *string) (*UsageStats, error) {
	whereParts := []string{"model_id = ?", "key_name = ?"}
	params := []any{modelID, keyName}
	if sinceCreatedAt != nil {
		whereParts = append(whereParts, "created_at >= ?")
		params = append(params, *sinceCreatedAt)
	}
	whereSQL := strings.Join(whereParts, " AND ")

	query := "SELECT " + usageAggregates + " FROM request_metrics WHERE " + whereSQL
	var scan statsScan
	if err := s.db().QueryRow(query, params...).Scan(scan.dests()...); err != nil {
		return nil, err
	}
	stats := scan.stats()

	statusParams := []any{modelID, keyName}
	statusWhere := "model_id = ? AND key_name = ? AND status_code IS NOT NULL"
	if sinceCreatedAt != nil {
		statusWhere += " AND created_at >= ?"
		statusParams = append(statusParams, *sinceCreatedAt)
	}
	statusRows, err := s.db().Query(
		"SELECT status_code, COUNT(*) AS total\n"+
			"            FROM request_metrics\n"+
			"            WHERE "+statusWhere+"\n"+
			"            GROUP BY status_code ORDER BY status_code",
		statusParams...,
	)
	if err != nil {
		return nil, err
	}
	defer statusRows.Close()
	for statusRows.Next() {
		var statusCode sql.NullInt64
		var total int64
		if err := statusRows.Scan(&statusCode, &total); err != nil {
			return nil, err
		}
		stats.StatusCodes[nullStringString(statusCode)] = total
	}
	return stats, statusRows.Err()
}

// RequestHistoryParams 是 request_history() 的参数（metrics.py:263）。
//
// limit / before_id 用指针，以便区分「未传」与「传了 0/负数」——后者要报错。
type RequestHistoryParams struct {
	Hours            *float64
	CallerType       *string
	ModelID          *string
	RequestedModelID *string
	ProviderID       *string
	PoolName         *string
	UpstreamModelID  *string
	KeyName          *string
	StatusCode       *int64
	Success          *bool
	Attributed       *bool
	// Dimensions 非空时只返回符合这组多值维度的请求（本项目新增，参照实现没有；维度内
	// OR、维度间 AND，见 dimensions.go）。/metrics/requests 从不填它，只有
	// FilteredMetrics 的明细会走这里。
	//
	// 它不进响应里的 filters：那是已发布形状，多一个键就变了。嵌入后同名的 Success 被
	// 外层遮蔽：`params.Success` 恒指上面那个已发布的单值参数。
	Dimensions
	Limit    int64
	BeforeID *int64
}

// RequestHistory 对应 request_history()（metrics.py:263）。
func (s *Store) RequestHistory(params RequestHistoryParams) (*canonical.Value, error) {
	return s.requestHistorySync(params, nowBeijing())
}

// requestHistorySync 是 RequestHistory 的主体，now 由调用方给定。
//
// 拆出来是为了让「一把访问密钥的整页读数」能复用同一条取数路径并**共用同一个时间
// 窗口**（见 accesskeymetrics.go）：那边先定下 now，再依次取 snapshot / series /
// 明细，三次读数因此落在同一个 created_at <= now 的封口上。
func (s *Store) requestHistorySync(params RequestHistoryParams, now time.Time) (*canonical.Value, error) {
	// 校验顺序照抄：hours → limit → before_id。
	if params.Hours != nil && *params.Hours <= 0 {
		return nil, formatValidationError("hours must be greater than zero or null")
	}
	if params.Limit < 1 || params.Limit > 200 {
		return nil, formatValidationError("limit must be between 1 and 200")
	}
	if params.BeforeID != nil && *params.BeforeID <= 0 {
		return nil, formatValidationError("before_id must be greater than zero")
	}

	var since *string
	if params.Hours != nil {
		value := formatISO(addHours(now, *params.Hours))
		since = &value
	}
	query := queryFilter{
		CallerType:       params.CallerType,
		ModelID:          params.ModelID,
		RequestedModelID: params.RequestedModelID,
		ProviderID:       params.ProviderID,
		PoolName:         params.PoolName,
		UpstreamModelID:  params.UpstreamModelID,
		KeyName:          params.KeyName,
		StatusCode:       params.StatusCode,
		Success:          params.Success,
		Attributed:       params.Attributed,
		Dimensions:       params.Dimensions,
	}
	untilStr := formatISO(now)
	filter := query.metricFilter(since, &untilStr)
	whereSQL, parameters := filter.sql()

	summary, err := s.queryFilteredStats(whereSQL, parameters)
	if err != nil {
		return nil, err
	}

	var earliest, latest sql.NullString
	var total int64
	boundsQuery := "SELECT MIN(created_at) AS earliest, MAX(created_at) AS latest, COUNT(*) AS total FROM request_metrics" + whereSQL
	if err := s.db().QueryRow(boundsQuery, parameters...).Scan(&earliest, &latest, &total); err != nil {
		return nil, err
	}

	rateSince := formatISO(addSeconds(now, RateWindowSeconds))
	rateWhere, rateParams := query.metricFilter(&rateSince, &untilStr).sql()
	rateStats, err := s.queryFilteredStats(rateWhere, rateParams)
	if err != nil {
		return nil, err
	}

	// 多取一条用于判断 has_more，取完再截断。
	itemWhere := whereSQL
	itemParams := make([]any, len(parameters))
	copy(itemParams, parameters)
	if params.BeforeID != nil {
		itemWhere = appendFilter(itemWhere, "id < ?")
		itemParams = append(itemParams, *params.BeforeID)
	}
	// 四条 LEFT JOIN 取「请求的来源、形态与访问密钥归属」：工作空间、客户端地址、请求
	// 形态、发起请求的访问密钥各在一张旁挂表里，都不是 request_metrics 的列（理由见
	// schema.go）。LEFT 而不是 INNER：没有归属的行（历史行、不走 proxy 的写入路径、
	// 完整权限与工作空间凭据发的请求）必须照常出现在明细里，那些字段为 null。
	//
	// JOIN 条件里的 request_metrics.id 不写别名：whereSQL 用的是裸列名
	// （见 stats.go 的 metricFilter.sql），给主表起别名会让两边的列名对不上。
	// 四张旁挂表只有 request_id 与自己的列，不存在列名歧义——访问密钥过滤在
	// whereSQL 里追加的那条子查询同样引用裸 `id`，靠的也是这一点。
	itemQuery := "SELECT id, created_at, caller_type, model_id, requested_model_id,\n" +
		"                   provider_id, pool_name, upstream_model_id, key_name,\n" +
		"                   status_code, success, retried, prompt_tokens,\n" +
		"                   completion_tokens, total_tokens, cached_tokens,\n" +
		"                   cache_creation_input_tokens, cache_read_input_tokens,\n" +
		"                   first_token_ms, duration_ms,\n" +
		"                   EXISTS(SELECT 1 FROM request_empty_output WHERE request_id = request_metrics.id),\n" +
		"                   w.workspace, s.client_addr, s.user_agent,\n" +
		"                   sh.stream, sh.api_format, sh.reasoning_effort,\n" +
		"                   ak.access_key_id, rb.billing_details, g.first_text_ms, g.last_text_ms, g.text_events,\n" +
		"                   g.reasoning_tokens, g.estimated_first_tokens, g.has_tool_calls, g.other_output,\n" +
		"                   g.first_output_ms, g.last_output_ms, g.output_events\n" +
		"            FROM request_metrics\n" +
		"            LEFT JOIN request_generation g ON g.request_id = request_metrics.id\n" +
		"            LEFT JOIN request_billing rb ON rb.request_id = request_metrics.id\n" +
		"            LEFT JOIN request_workspace w ON w.request_id = request_metrics.id\n" +
		"            LEFT JOIN request_source s ON s.request_id = request_metrics.id\n" +
		"            LEFT JOIN request_shape sh ON sh.request_id = request_metrics.id\n" +
		"            LEFT JOIN request_access_key ak ON ak.request_id = request_metrics.id" +
		itemWhere + "\n" +
		"            ORDER BY id DESC LIMIT ?"
	rows, err := s.db().Query(itemQuery, append(itemParams, params.Limit+1)...)
	if err != nil {
		return nil, err
	}
	items := make([]*canonical.Value, 0, params.Limit)
	prices := s.billingIndex()
	hasMore := false
	count := int64(0)
	for rows.Next() {
		if count == params.Limit {
			hasMore = true
			break
		}
		item, err := requestItem(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		attachRequestBilling(item, prices)
		items = append(items, item)
		count++
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	var nextBeforeID *canonical.Value
	if hasMore && len(items) > 0 {
		nextBeforeID = items[len(items)-1].Lookup("id")
	} else {
		nextBeforeID = canonical.NewNull()
	}

	// window.from：hours 给了就用 since，否则回退到库里的最早时间（可能为 null）。
	var from *canonical.Value
	if since != nil {
		from = canonical.NewString(*since)
	} else {
		from = nullableString(earliest)
	}

	return canonical.NewObjectOf(
		canonical.ObjectPair{Key: "count_semantics", Value: canonical.NewString(CountSemantics)},
		canonical.ObjectPair{Key: "window", Value: canonical.NewObjectOf(
			canonical.ObjectPair{Key: "from", Value: from},
			canonical.ObjectPair{Key: "to", Value: canonical.NewString(untilStr)},
			canonical.ObjectPair{Key: "hours", Value: hoursValue(params.Hours)},
		)},
		canonical.ObjectPair{Key: "filters", Value: canonical.NewObjectOf(query.filterPairs()...)},
		canonical.ObjectPair{Key: "rate_window_seconds", Value: canonical.NewIntValue(RateWindowSeconds)},
		canonical.ObjectPair{Key: "current_rpm", Value: canonical.NewIntValue(rateStats.Requests)},
		canonical.ObjectPair{Key: "current_tpm", Value: canonical.NewIntValue(rateStats.TotalTokens)},
		canonical.ObjectPair{Key: "summary", Value: summary.dict()},
		canonical.ObjectPair{Key: "latest_request_at", Value: nullableString(latest)},
		canonical.ObjectPair{Key: "total_items", Value: canonical.NewIntValue(total)},
		canonical.ObjectPair{Key: "items", Value: canonical.NewArray(items...)},
		canonical.ObjectPair{Key: "next_before_id", Value: nextBeforeID},
	), nil
}

// TimeSeriesParams 是 time_series() 的参数（metrics.py:300）。
type TimeSeriesParams struct {
	Hours            float64
	BucketSeconds    int64
	CallerType       *string
	ModelID          *string
	RequestedModelID *string
	ProviderID       *string
	PoolName         *string
	UpstreamModelID  *string
	KeyName          *string
	StatusCode       *int64
	Success          *bool
	Attributed       *bool
	// Dimensions 非空时只统计符合这组多值维度的请求（本项目新增，参照实现没有；维度内
	// OR、维度间 AND，见 dimensions.go）。/metrics/series 的处理器从不填它。
	//
	// 它不进响应里的 filters：那是已发布形状，多一个键就变了。
	Dimensions
}

// TimeSeries 对应 time_series()（metrics.py:300）。
func (s *Store) TimeSeries(params TimeSeriesParams) (*canonical.Value, error) {
	now := nowBeijing()

	if params.Hours <= 0 {
		return nil, formatValidationError("hours must be greater than zero")
	}
	if params.BucketSeconds <= 0 {
		return nil, formatValidationError("bucket_seconds must be greater than zero")
	}
	if seriesPointLimitExceeded(params.Hours, params.BucketSeconds) {
		return nil, formatValidationError("time series cannot exceed %d points", MaxSeriesPoints)
	}

	firstEpoch := bucketEpoch(addHours(now, params.Hours), params.BucketSeconds)
	query := queryFilter{
		CallerType:       params.CallerType,
		ModelID:          params.ModelID,
		RequestedModelID: params.RequestedModelID,
		ProviderID:       params.ProviderID,
		PoolName:         params.PoolName,
		UpstreamModelID:  params.UpstreamModelID,
		KeyName:          params.KeyName,
		StatusCode:       params.StatusCode,
		Success:          params.Success,
		Attributed:       params.Attributed,
		Dimensions:       params.Dimensions,
	}
	points, err := s.seriesPoints(query, params.BucketSeconds, firstEpoch, now)
	if err != nil {
		return nil, err
	}

	return canonical.NewObjectOf(
		canonical.ObjectPair{Key: "count_semantics", Value: canonical.NewString(CountSemantics)},
		canonical.ObjectPair{Key: "window", Value: canonical.NewObjectOf(
			canonical.ObjectPair{Key: "from", Value: canonical.NewString(formatISO(fromUnix(firstEpoch)))},
			canonical.ObjectPair{Key: "to", Value: canonical.NewString(formatISO(now))},
			canonical.ObjectPair{Key: "hours", Value: canonical.NewFloat(params.Hours)},
		)},
		canonical.ObjectPair{Key: "filters", Value: canonical.NewObjectOf(query.filterPairs()...)},
		canonical.ObjectPair{Key: "bucket_seconds", Value: canonical.NewIntValue(params.BucketSeconds)},
		canonical.ObjectPair{Key: "points", Value: points},
	), nil
}

// seriesPoints 产出 [firstEpoch, now] 内按 bucketSeconds 分桶、补零后的点数组。
//
// 从 TimeSeries 抽出来是为了让「一把访问密钥的整页读数」（accesskeymetrics.go）能用同
// 一份取数：那张页面上的三份读数必须共用同一个时间窗口，各自再取一次 now 会让它们的
// 窗口边界差出几微秒（看起来无关紧要，但那是「同一窗口」这句话唯一可验证的含义）。
//
// 调用方负责参数校验与 firstEpoch 的桶对齐；SQL 与 TimeSeries 逐字节相同。
func (s *Store) seriesPoints(
	query queryFilter,
	bucketSeconds, firstEpoch int64,
	now time.Time,
) (*canonical.Value, error) {
	startStr := formatISO(fromUnix(firstEpoch))
	untilStr := formatISO(now)
	whereSQL, parameters := query.metricFilter(&startStr, &untilStr).sql()

	bucketParams := []any{
		int64(BucketAnchorEpoch),
		bucketSeconds,
		bucketSeconds,
		int64(BucketAnchorEpoch),
	}
	bucketExpression := bucketSQL
	allParams := append(append([]any{}, bucketParams...), parameters...)

	buckets := map[int64]*UsageStats{}
	rows, err := s.db().Query(
		"SELECT "+bucketExpression+" AS bucket_epoch, "+usageAggregates+
			" FROM request_metrics"+whereSQL+
			" GROUP BY bucket_epoch ORDER BY bucket_epoch",
		allParams...,
	)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var epoch sql.NullInt64
		dests := append([]any{&epoch}, (&statsScan{}).dests()...)
		var scan statsScan
		dests = append([]any{&epoch}, scan.dests()...)
		if err := rows.Scan(dests...); err != nil {
			rows.Close()
			return nil, err
		}
		if !epoch.Valid {
			// created_at 不是合法日期时 strftime 返回 NULL，整行丢弃。
			continue
		}
		buckets[epoch.Int64] = scan.stats()
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	statusWhere := appendFilter(whereSQL, "status_code IS NOT NULL")
	statusRows, err := s.db().Query(
		"SELECT "+bucketExpression+" AS bucket_epoch, status_code, COUNT(*) AS total"+
			" FROM request_metrics"+statusWhere+
			" GROUP BY bucket_epoch, status_code ORDER BY bucket_epoch, status_code",
		allParams...,
	)
	if err != nil {
		return nil, err
	}
	for statusRows.Next() {
		var epoch sql.NullInt64
		var statusCode sql.NullInt64
		var total int64
		if err := statusRows.Scan(&epoch, &statusCode, &total); err != nil {
			statusRows.Close()
			return nil, err
		}
		stats, ok := buckets[epoch.Int64]
		if !ok {
			stats = &UsageStats{StatusCodes: map[string]int64{}}
			buckets[epoch.Int64] = stats
		}
		stats.StatusCodes[nullStringString(statusCode)] = total
	}
	if err := statusRows.Err(); err != nil {
		statusRows.Close()
		return nil, err
	}
	statusRows.Close()

	// 补齐空桶：从 firstEpoch 到 lastEpoch 每步一点，让前端拿到连续的序列。
	points := canonical.NewArray()
	for _, bucket := range seriesBuckets(firstEpoch, bucketSeconds, now) {
		stats, ok := buckets[bucket.Epoch]
		if !ok {
			stats = &UsageStats{StatusCodes: map[string]int64{}}
		}
		statsDict := stats.dict()
		point := canonical.NewObjectOf(
			canonical.ObjectPair{Key: "started_at", Value: canonical.NewString(formatISO(bucket.StartedAt))},
			canonical.ObjectPair{Key: "ended_at", Value: canonical.NewString(formatISO(bucket.EndedAt))},
			canonical.ObjectPair{Key: "complete", Value: canonical.NewBool(bucket.Complete)},
		)
		for _, key := range statsDict.Obj.Keys() {
			value, _ := statsDict.Obj.Get(key)
			point.SetKey(key, value)
		}
		points.Arr = append(points.Arr, point)
	}
	return points, nil
}

// seriesBucket 是零填充网格上的一个桶。
type seriesBucket struct {
	// Epoch 是桶起点的 unix 秒，与 bucketSQL 算出的 bucket_epoch 同一个值（取数结果按它
	// 定位到桶上）。
	Epoch     int64
	StartedAt time.Time
	EndedAt   time.Time
	// Complete 为 false 表示桶的结束时刻还在 now 之后：最后那个桶还在填充中，界面据此
	// 区分「这一格确实是 0」与「这一格还没走完」。
	Complete bool
}

// seriesBuckets 列出 [firstEpoch, bucketEpoch(now)] 上按 bucketSeconds 铺开的全部桶。
//
// 这是 seriesPoints 零填充的那张网格。单独拆出来是为了让按维度拆分的趋势
// （UsageBreakdown）**复用同一张网格**而不是另算一遍边界：两份读数的 started_at 与
// complete 必须逐桶相同，同一个时间片在两张图上才是同一列。调用方负责 firstEpoch 的桶
// 对齐（bucketEpoch）。
func seriesBuckets(firstEpoch, bucketSeconds int64, now time.Time) []seriesBucket {
	lastEpoch := bucketEpoch(now, bucketSeconds)
	if lastEpoch < firstEpoch {
		return nil
	}
	buckets := make([]seriesBucket, 0, (lastEpoch-firstEpoch)/bucketSeconds+1)
	for epoch := firstEpoch; epoch <= lastEpoch; epoch += bucketSeconds {
		startedAt := fromUnix(epoch)
		endedAt := startedAt.Add(time.Duration(bucketSeconds) * time.Second)
		buckets = append(buckets, seriesBucket{
			Epoch:     epoch,
			StartedAt: startedAt,
			EndedAt:   endedAt,
			Complete:  !endedAt.After(now),
		})
	}
	return buckets
}

// db 返回读连接池；只读查询都走它。
func (s *Store) db() *sql.DB { return s.readDB }

// bucketSQL 是分桶表达式，对应 metrics.py:473。
//
// 用 SQLite 的 strftime 而非在 Go 侧算：created_at 是文本，只有 SQLite 的
// 日期解析规则能保证与参照实现一致（包括对非法日期返回 NULL）。整数除法的
// 截断方向也由 SQLite 决定，跨桶边界的点位才不会位移。
const bucketSQL = "((CAST(strftime('%s', created_at) AS INTEGER) - ?) / ?) * ? + ?"
