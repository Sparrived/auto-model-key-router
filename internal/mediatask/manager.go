package mediatask

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Sparrived/auto-model-key-router/internal/mediaadapter"
)

// ExecutionOutput 是后台执行器完成一次上游视频生成并取回成品后的结果。
type ExecutionOutput struct {
	Data []byte
	MIME string
}

// Executor 执行一次已领取的任务。ctx 独立于提交 HTTP 请求的生命周期，受任务超时约束。
type Executor interface {
	Execute(ctx context.Context, task *Task) (*ExecutionOutput, error)
}

// ExecutorFunc 适配函数为 Executor。
type ExecutorFunc func(ctx context.Context, task *Task) (*ExecutionOutput, error)

func (f ExecutorFunc) Execute(ctx context.Context, task *Task) (*ExecutionOutput, error) {
	return f(ctx, task)
}

// Options 配置异步视频任务管理器。
type Options struct {
	Dir               string // 持久化目录；为空时 New 创建私有临时目录并在 Close 时删除
	QueueCapacity     int    // 最大 queued 任务数（有界队列），默认 128
	Workers           int    // 同时执行任务的 worker 数，默认 2
	MaxPayloadBytes   int64  // 单个任务持久化载荷上限，默认 64 MiB
	MaxPayloadStore   int64  // 全部未过期任务载荷总容量，默认 512 MiB
	MaxSpoolBytes     int64  // 成品文件磁盘总容量，默认 2 GiB
	MaxActivePerOwner int    // 单个调用方 queued+in_progress 上限，默认 32
	DefaultTimeout    time.Duration
	DefaultResultTTL  time.Duration
	DefaultTaskTTL    time.Duration
	Clock             func() time.Time
	Logger            *slog.Logger
	Executor          Executor
}

// Manager 管理持久化异步视频任务的入队、后台并发执行、所有权、幂等与过期清理。
type Manager struct {
	opts      Options
	store     *store
	dir       string
	ownsDir   bool
	spoolDir  string
	ctx       context.Context
	cancel    context.CancelFunc
	signal    chan struct{}
	wakeClean chan struct{}
	wg        sync.WaitGroup
	mu        sync.Mutex
	closed    bool
	closeOnce sync.Once
	closeDone chan struct{}
}

// New 打开存储、清理异常退出遗留的临时文件、标记中断任务失败（绝不重发）、恢复 queued 任务并启动 worker。
func New(opts Options) (*Manager, error) {
	if opts.Executor == nil {
		return nil, errors.New("media task Executor 不能为空")
	}
	if opts.QueueCapacity <= 0 {
		opts.QueueCapacity = 128
	}
	if opts.Workers <= 0 {
		opts.Workers = 2
	}
	if opts.MaxPayloadBytes <= 0 {
		opts.MaxPayloadBytes = 64 << 20
	}
	if opts.MaxPayloadStore <= 0 {
		opts.MaxPayloadStore = 512 << 20
	}
	if opts.MaxSpoolBytes <= 0 {
		opts.MaxSpoolBytes = 2 << 30
	}
	if opts.MaxActivePerOwner <= 0 {
		opts.MaxActivePerOwner = 32
	}
	if opts.DefaultTimeout <= 0 {
		opts.DefaultTimeout = 30 * time.Minute
	}
	if opts.DefaultResultTTL <= 0 {
		opts.DefaultResultTTL = time.Hour
	}
	if opts.DefaultTaskTTL <= 0 {
		opts.DefaultTaskTTL = 24 * time.Hour
	}
	if opts.Clock == nil {
		opts.Clock = time.Now
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}

	dir := opts.Dir
	ownsDir := false
	if dir == "" {
		var err error
		dir, err = os.MkdirTemp("", "amkr-media-tasks-*")
		if err != nil {
			return nil, err
		}
		ownsDir = true
	}
	s, err := openStore(dir)
	if err != nil {
		if ownsDir {
			_ = os.RemoveAll(dir)
		}
		return nil, err
	}
	spoolDir := filepath.Join(filepath.Dir(s.path), "files")
	ctx, cancel := context.WithCancel(context.Background())
	m := &Manager{
		opts: opts, store: s, dir: filepath.Dir(s.path), ownsDir: ownsDir, spoolDir: spoolDir,
		ctx: ctx, cancel: cancel, signal: make(chan struct{}, 1), wakeClean: make(chan struct{}, 1),
		closeDone: make(chan struct{}),
	}

	// 启动清理：先清掉上次异常退出残留的 .part，再把已发出的 in_progress 标记为失败（不重试）。
	m.removeOrphanPartsOnStartup()
	now := m.now().Unix()
	if err := s.markInterruptedAtStartup(now); err != nil {
		cancel()
		_ = s.close()
		if ownsDir {
			_ = os.RemoveAll(dir)
		}
		return nil, err
	}
	m.cleanupExpiredLocked(now)

	for i := 0; i < opts.Workers; i++ {
		m.wg.Add(1)
		go m.workerLoop()
	}
	m.wg.Add(1)
	go m.cleanupLoop()
	go func() {
		m.wg.Wait()
		close(m.closeDone)
	}()
	return m, nil
}

func (m *Manager) now() time.Time { return m.opts.Clock() }

// MaxVideoBytes 返回成品下载允许的单文件最大字节数（保证能放进 spool 容量）。
func (m *Manager) MaxVideoBytes() int64 {
	limit := int64(512 << 20)
	if m.opts.MaxSpoolBytes < limit {
		limit = m.opts.MaxSpoolBytes
	}
	return limit
}

// SubmitInput 是一次创建任务的请求参数。
type SubmitInput struct {
	Model              string
	RequestedModelName string
	ResolvedModelID    string
	RoutePath          string
	RequestedKeyName   string
	Workspace          string
	CallerType         string
	OwnerID            string
	AccessKeyID        string
	Seconds            string
	Size               string
	IdempotencyKey     string
	PayloadJSON        []byte
	TimeoutSeconds     float64
	ResultTTLSeconds   float64
	TaskTTLSeconds     float64
}

// Submit 写入一条 queued 任务（或在幂等命中时返回已有任务，不重复入队）。
func (m *Manager) Submit(in SubmitInput) (*Task, bool, error) {
	m.mu.Lock()
	closed := m.closed
	m.mu.Unlock()
	if closed {
		return nil, false, errors.New("视频任务管理器已关闭")
	}
	idem := strings.TrimSpace(in.IdempotencyKey)
	if len(idem) > 200 {
		return nil, false, mediaadapter.NewError(400, "invalid_idempotency_key", mediaadapter.StageClientValidation, "Idempotency-Key 长度不能超过 200 字符")
	}
	if len(in.PayloadJSON) == 0 || int64(len(in.PayloadJSON)) > m.opts.MaxPayloadBytes {
		return nil, false, mediaadapter.NewError(413, "task_payload_too_large", mediaadapter.StageClientValidation, "视频任务载荷为空或超过大小上限（%d 字节）", m.opts.MaxPayloadBytes)
	}

	timeoutSec := in.TimeoutSeconds
	if timeoutSec <= 0 {
		timeoutSec = m.opts.DefaultTimeout.Seconds()
	}
	resultTTLSec := in.ResultTTLSeconds
	if resultTTLSec <= 0 {
		resultTTLSec = m.opts.DefaultResultTTL.Seconds()
	}
	taskTTLSec := in.TaskTTLSeconds
	if taskTTLSec <= 0 {
		taskTTLSec = m.opts.DefaultTaskTTL.Seconds()
	}
	if taskTTLSec < resultTTLSec {
		taskTTLSec = resultTTLSec
	}

	nowTime := m.now()
	now := nowTime.Unix()
	zeroProgress := 0
	t := &Task{
		Status:             StatusQueued,
		Model:              in.Model,
		RequestedModelName: in.RequestedModelName,
		ResolvedModelID:    in.ResolvedModelID,
		RoutePath:          in.RoutePath,
		RequestedKeyName:   in.RequestedKeyName,
		Workspace:          in.Workspace,
		CallerType:         in.CallerType,
		OwnerID:            in.OwnerID,
		AccessKeyID:        in.AccessKeyID,
		Seconds:            in.Seconds,
		Size:               in.Size,
		Progress:           &zeroProgress,
		CreatedAt:          now,
		UpdatedAt:          now,
		ExpiresAt:          now + int64(taskTTLSec),
		IdempotencyKey:     idem,
		RequestDigest:      ComputeRequestDigest(in.RoutePath, in.Model, in.PayloadJSON),
		PayloadJSON:        append([]byte(nil), in.PayloadJSON...),
		TimeoutSeconds:     timeoutSec,
		ResultTTLSeconds:   resultTTLSec,
	}
	task, outcome, err := m.store.insertNew(t, m.opts.QueueCapacity, m.opts.MaxActivePerOwner, m.opts.MaxPayloadStore)
	if err != nil {
		switch {
		case errors.Is(err, ErrQueueFull), errors.Is(err, ErrOwnerLimit), errors.Is(err, ErrStorageFull):
			return nil, false, mediaadapter.NewError(429, "task_queue_full", mediaadapter.StageQueue, "%s", err.Error())
		case errors.Is(err, ErrIdempotencyConflict):
			return nil, false, mediaadapter.NewError(409, "idempotency_conflict", mediaadapter.StageClientValidation, "%s", err.Error())
		default:
			m.opts.Logger.Error("写入视频任务存储失败", "error", err)
			return nil, false, mediaadapter.NewError(500, "task_store_error", mediaadapter.StageTask, "写入视频任务存储失败")
		}
	}
	if outcome == insertReplay {
		return task, true, nil
	}
	select {
	case m.signal <- struct{}{}:
	default:
	}
	return task, false, nil
}

// Get 读取任务记录。
func (m *Manager) Get(id string) (*Task, error) {
	t, err := m.store.get(id)
	if errors.Is(err, ErrNotFound) {
		return nil, ErrNotFound
	}
	return t, err
}

// OpenContent 打开已完成任务的成品文件（调用方负责 Close）。
// 若成品已过期或已被容量清理，返回 ErrResultExpired / ErrResultUnavailable。
func (m *Manager) OpenContent(id string) (*os.File, int64, string, error) {
	t, err := m.Get(id)
	if err != nil {
		return nil, 0, "", err
	}
	if t.Status != StatusCompleted {
		return nil, 0, "", ErrResultUnavailable
	}
	if t.ResultFile == "" || (t.ContentExpiresAt > 0 && m.now().Unix() >= t.ContentExpiresAt) {
		return nil, 0, "", ErrResultExpired
	}
	path := m.store.filePath(t.ResultFile)
	if path == "" || filepath.Dir(path) != m.spoolDir {
		return nil, 0, "", ErrResultUnavailable
	}
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, 0, "", ErrResultExpired
		}
		return nil, 0, "", ErrResultUnavailable
	}
	info, err := f.Stat()
	if err != nil || info.Size() <= 0 {
		_ = f.Close()
		return nil, 0, "", ErrResultUnavailable
	}
	return f, info.Size(), t.ResultMIME, nil
}

func (m *Manager) workerLoop() {
	defer m.wg.Done()
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-m.ctx.Done():
			return
		default:
		}
		task, err := m.store.claimNextQueued(m.now().Unix())
		if err != nil {
			m.opts.Logger.Warn("领取视频任务失败", "error", err)
		}
		if task != nil {
			m.runOne(task)
			continue
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(200 * time.Millisecond)
		select {
		case <-m.ctx.Done():
			return
		case <-m.signal:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		case <-timer.C:
		}
	}
}

func (m *Manager) runOne(task *Task) {
	timeout := time.Duration(task.TimeoutSeconds * float64(time.Second))
	if timeout <= 0 {
		timeout = m.opts.DefaultTimeout
	}
	ctx, cancel := context.WithTimeout(m.ctx, timeout)
	defer cancel()

	out, execErr := m.opts.Executor.Execute(ctx, task)
	now := m.now().Unix()
	if execErr != nil {
		code, stage := "upstream_generation_failed", mediaadapter.StageUpstreamGenerate
		var ae *mediaadapter.Error
		if errors.As(execErr, &ae) && ae != nil {
			code, stage = ae.Code, ae.Stage
		}
		switch {
		case m.ctx.Err() != nil:
			// 进程关停导致的中断：任务已发出，结果未知，绝不自动重投。
			_ = m.store.markFailed(task.ID, "interrupted", mediaadapter.StageInterrupted,
				"服务关停中断上游生成，结果未知且不会自动重试", now)
		case errors.Is(ctx.Err(), context.DeadlineExceeded):
			_ = m.store.markFailed(task.ID, "task_timeout", mediaadapter.StageTaskTimeout,
				fmt.Sprintf("视频生成任务超过 %d 秒超时上限", int(timeout.Seconds())), now)
		case errors.Is(ctx.Err(), context.Canceled):
			_ = m.store.markFailed(task.ID, "interrupted", mediaadapter.StageInterrupted,
				"后台任务上下文取消，上游结果未知且不会自动重试", now)
		default:
			msg := "视频生成失败"
			if ae != nil {
				msg = ae.Message
			}
			_ = m.store.markFailed(task.ID, code, stage, mediaadapter.SanitizeMessage(msg), now)
		}
		return
	}
	if out == nil || len(out.Data) == 0 {
		_ = m.store.markFailed(task.ID, "empty_media", mediaadapter.StageMediaParse, "视频生成完成但未取得成品内容", now)
		return
	}
	mimeType := mediaadapter.SniffVideoMIME(out.Data)
	if mimeType == "" {
		_ = m.store.markFailed(task.ID, "unsupported_media_type", mediaadapter.StageMediaParse, "视频成品不是有效的 MP4/WebM/MOV 容器", now)
		return
	}
	_ = out.MIME // 以真实文件魔数为准，不信任外部传入标签

	if int64(len(out.Data)) > m.MaxVideoBytes() {
		_ = m.store.markFailed(task.ID, "video_too_large", mediaadapter.StageMediaDownload, "视频成品超过单文件容量上限", now)
		return
	}
	contentExpires := now + int64(task.ResultTTLSeconds)
	if err := m.persistSpoolFile(task.ID, mimeType, out.Data, contentExpires, now); err != nil {
		_ = m.store.markFailed(task.ID, "storage_limit", mediaadapter.StageTask, "保存视频成品失败或磁盘容量不足", now)
	}
}

// persistSpoolFile 写私有临时 .part（0600）后原子改名；先清理过期/最旧成品以满足总容量上限。
func (m *Manager) persistSpoolFile(id, mimeType string, data []byte, contentExpires, now int64) error {
	s := m.store
	s.mu.Lock()
	defer s.mu.Unlock()

	// 过期成品优先清理。
	var expired []string
	rows, err := s.db.Query(`SELECT id, result_file FROM media_tasks WHERE result_file <> '' AND content_expires_at > 0 AND content_expires_at <= ?`, now)
	if err == nil {
		for rows.Next() {
			var rowID, fileName string
			if rows.Scan(&rowID, &fileName) == nil {
				expired = append(expired, rowID)
			}
		}
		_ = rows.Close()
	}
	for _, rowID := range expired {
		m.deleteResultFileLocked(rowID)
	}

	// 容量不足时从最旧已完成结果开始淘汰（绝不淘汰正在执行的任务）。
	for {
		var used int64
		if err := s.db.QueryRow(`SELECT COALESCE(SUM(result_bytes), 0) FROM media_tasks WHERE result_file <> ''`).Scan(&used); err != nil {
			return err
		}
		if used+int64(len(data)) <= m.opts.MaxSpoolBytes {
			break
		}
		var oldestID string
		err := s.db.QueryRow(`SELECT id FROM media_tasks WHERE result_file <> '' AND status = ? ORDER BY completed_at ASC, created_at ASC LIMIT 1`, StatusCompleted).Scan(&oldestID)
		if err != nil {
			return fmt.Errorf("成品磁盘容量不足")
		}
		m.deleteResultFileLocked(oldestID)
	}

	ext := mediaadapter.ExtensionForMIME(mimeType)
	finalName := id + ext
	partName := id + ext + ".part"
	partPath := s.filePath(partName)
	finalPath := s.filePath(finalName)
	if partPath == "" || finalPath == "" {
		return errors.New("非法成品文件名")
	}
	if err := os.WriteFile(partPath, data, 0o600); err != nil {
		_ = os.Remove(partPath)
		return err
	}
	_ = os.Chmod(partPath, 0o600)
	if err := os.Rename(partPath, finalPath); err != nil {
		_ = os.Remove(partPath)
		return err
	}
	ok, err := s.markCompletedLocked(id, finalName, mimeType, int64(len(data)), contentExpires, now)
	if err != nil || !ok {
		_ = os.Remove(finalPath)
		if err == nil {
			err = errors.New("任务已不在执行中，丢弃迟到结果")
		}
		return err
	}
	return nil
}

func (m *Manager) deleteResultFileLocked(id string) {
	row := m.store.db.QueryRow(`SELECT result_file FROM media_tasks WHERE id=?`, id)
	var fileName string
	if row.Scan(&fileName) == nil && fileName != "" {
		if p := m.store.filePath(fileName); p != "" {
			_ = os.Remove(p)
		}
	}
	_ = m.store.clearResultRowLocked(id)
}

func (m *Manager) removeOrphanPartsOnStartup() {
	entries, err := os.ReadDir(m.spoolDir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		// files/ 是 AMKR 专用私有成品目录；上次异常退出残留的 .part 一律清除。
		if strings.HasSuffix(entry.Name(), ".part") {
			_ = os.Remove(filepath.Join(m.spoolDir, entry.Name()))
		}
	}
}

func (m *Manager) cleanupExpiredLocked(now int64) {
	s := m.store
	s.mu.Lock()
	defer s.mu.Unlock()

	// 1) 成品到期但任务记录仍在：只删除成品文件，状态查询仍可用并返回 410 语义。
	rows, err := s.db.Query(`SELECT id, result_file FROM media_tasks WHERE result_file <> '' AND content_expires_at > 0 AND content_expires_at <= ?`, now)
	if err == nil {
		var ids []string
		for rows.Next() {
			var rowID, fn string
			if rows.Scan(&rowID, &fn) == nil {
				ids = append(ids, rowID)
			}
		}
		_ = rows.Close()
		for _, id := range ids {
			m.deleteResultFileLocked(id)
		}
	}

	// 2) 整条任务记录到期：连同成品文件一并删除。
	rows, err = s.db.Query(`SELECT id FROM media_tasks WHERE expires_at <= ?`, now)
	if err == nil {
		var ids []string
		for rows.Next() {
			var id string
			if rows.Scan(&id) == nil {
				ids = append(ids, id)
			}
		}
		_ = rows.Close()
		for _, id := range ids {
			// 读取文件名后删除（deleteResultFileLocked 会把 result_file 清空，因此先查）。
			var fn string
			_ = s.db.QueryRow(`SELECT result_file FROM media_tasks WHERE id=?`, id).Scan(&fn)
			_ = s.deleteRowAndFileLocked(id, fn)
		}
	}
}

func (m *Manager) cleanupLoop() {
	defer m.wg.Done()
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-m.ctx.Done():
			return
		case <-ticker.C:
			m.cleanupExpiredLocked(m.now().Unix())
		}
	}
}

// Close 停止接收新任务、取消后台执行上下文并等待 worker 退出后关闭存储。
// 已开始但未完成的上游任务被标记为 interrupted（不会自动重投）。
func (m *Manager) Close() error {
	if m == nil {
		return nil
	}
	var err error
	m.closeOnce.Do(func() {
		m.mu.Lock()
		m.closed = true
		m.mu.Unlock()
		m.cancel()
		select {
		case <-m.closeDone:
		case <-time.After(15 * time.Second):
		}
		err = m.store.close()
		if m.ownsDir {
			_ = os.RemoveAll(m.dir)
		}
	})
	return err
}

// CanAccess 校验调用方是否有权读取某任务（跨 Access Key / Workspace 一律隔离）。
// fullLocal 表示完整权限的本地主 API Key。
func (m *Manager) CanAccess(t *Task, callerType, ownerID string, fullLocal bool) bool {
	if t == nil {
		return false
	}
	if fullLocal {
		return true
	}
	return t.CallerType == callerType && t.OwnerID == ownerID
}
