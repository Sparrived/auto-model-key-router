package mediatask

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

const IDPrefix = "video_amkr_"

const (
	StatusQueued     = "queued"
	StatusInProgress = "in_progress"
	StatusCompleted  = "completed"
	StatusFailed     = "failed"
)

var (
	ErrNotFound            = errors.New("视频任务不存在")
	ErrQueueFull           = errors.New("视频任务队列已满")
	ErrOwnerLimit          = errors.New("当前调用方的并发视频任务数已达上限")
	ErrStorageFull         = errors.New("视频任务存储空间不足")
	ErrIdempotencyConflict = errors.New("相同 Idempotency-Key 对应的请求内容不同")
	ErrResultExpired       = errors.New("视频成品已超过保存期限")
	ErrResultUnavailable   = errors.New("视频成品不可用")
)

// Task 是持久化的本地异步视频任务记录。
//
// 安全约束：绝不保存下游 API Key、Cookie、上游 Authorization、上游密钥或签名媒体 URL；
// AccessKeyID 只是配置里的非密钥标识符；成品字节保存在私有目录 files/ 下，DB 只存文件名与元数据。
type Task struct {
	ID                 string  `json:"id"`
	Status             string  `json:"status"`
	Model              string  `json:"model"`
	RequestedModelName string  `json:"-"`
	ResolvedModelID    string  `json:"-"`
	RoutePath          string  `json:"-"`
	RequestedKeyName   string  `json:"-"`
	Workspace          string  `json:"-"`
	CallerType         string  `json:"-"`
	OwnerID            string  `json:"-"`
	AccessKeyID        string  `json:"-"`
	Seconds            string  `json:"seconds,omitempty"`
	Size               string  `json:"size,omitempty"`
	Progress           *int    `json:"progress,omitempty"`
	CreatedAt          int64   `json:"created_at"`
	UpdatedAt          int64   `json:"-"`
	CompletedAt        int64   `json:"completed_at,omitempty"`
	ExpiresAt          int64   `json:"expires_at"`
	ContentExpiresAt   int64   `json:"content_expires_at,omitempty"`
	ResultFile         string  `json:"-"`
	ResultMIME         string  `json:"-"`
	ResultBytes        int64   `json:"-"`
	ErrorCode          string  `json:"-"`
	ErrorStage         string  `json:"-"`
	ErrorMessage       string  `json:"-"`
	IdempotencyKey     string  `json:"-"`
	RequestDigest      string  `json:"-"`
	PayloadJSON        []byte  `json:"-"`
	TimeoutSeconds     float64 `json:"-"`
	ResultTTLSeconds   float64 `json:"-"`
}

// PublicURL 返回经过鉴权的本地 content 接口路径（不暴露上游签名 URL）。
func (t *Task) PublicURL() string {
	if t.Status == StatusCompleted && t.ResultFile != "" {
		return "/v1/videos/" + t.ID + "/content"
	}
	return ""
}

// ComputeRequestDigest 绑定请求路径、对外模型、上游无关参数与参考图内容摘要。
func ComputeRequestDigest(routePath, model string, payload []byte) string {
	h := sha256.New()
	h.Write([]byte(routePath))
	h.Write([]byte{0})
	h.Write([]byte(model))
	h.Write([]byte{0})
	h.Write(payload)
	return hex.EncodeToString(h.Sum(nil))
}

func newTaskID() (string, error) {
	buf := make([]byte, 12)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return IDPrefix + hex.EncodeToString(buf), nil
}

const taskSchema = `
CREATE TABLE IF NOT EXISTS media_tasks (
  id TEXT PRIMARY KEY NOT NULL,
  status TEXT NOT NULL,
  model TEXT NOT NULL,
  requested_model_name TEXT NOT NULL,
  resolved_model_id TEXT NOT NULL,
  route_path TEXT NOT NULL,
  requested_key_name TEXT NOT NULL DEFAULT '',
  workspace TEXT NOT NULL DEFAULT 'default',
  caller_type TEXT NOT NULL,
  owner_id TEXT NOT NULL,
  access_key_id TEXT NOT NULL DEFAULT '',
  seconds TEXT NOT NULL DEFAULT '',
  size TEXT NOT NULL DEFAULT '',
  progress INTEGER,
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL,
  completed_at INTEGER NOT NULL DEFAULT 0,
  expires_at INTEGER NOT NULL,
  content_expires_at INTEGER NOT NULL DEFAULT 0,
  result_file TEXT NOT NULL DEFAULT '',
  result_mime TEXT NOT NULL DEFAULT '',
  result_bytes INTEGER NOT NULL DEFAULT 0,
  error_code TEXT NOT NULL DEFAULT '',
  error_stage TEXT NOT NULL DEFAULT '',
  error_message TEXT NOT NULL DEFAULT '',
  idempotency_key TEXT NOT NULL DEFAULT '',
  request_digest TEXT NOT NULL DEFAULT '',
  payload_json BLOB NOT NULL,
  timeout_seconds REAL NOT NULL,
  result_ttl_seconds REAL NOT NULL
);
CREATE INDEX IF NOT EXISTS media_tasks_expires ON media_tasks(expires_at);
CREATE INDEX IF NOT EXISTS media_tasks_status_created ON media_tasks(status, created_at);
CREATE INDEX IF NOT EXISTS media_tasks_owner_status ON media_tasks(caller_type, owner_id, status);
CREATE UNIQUE INDEX IF NOT EXISTS media_tasks_idem ON media_tasks(caller_type, owner_id, idempotency_key) WHERE idempotency_key <> '';
`

const taskColumns = `id, status, model, requested_model_name, resolved_model_id, route_path,
	requested_key_name, workspace, caller_type, owner_id, access_key_id, seconds, size, progress,
	created_at, updated_at, completed_at, expires_at, content_expires_at, result_file, result_mime,
	result_bytes, error_code, error_stage, error_message, idempotency_key, request_digest,
	payload_json, timeout_seconds, result_ttl_seconds`

type store struct {
	db   *sql.DB
	mu   sync.Mutex // 串行化写与“检查后插入”事务，消除 TOCTOU 与 SQLITE_BUSY
	path string
}

func openStore(dir string) (*store, error) {
	if dir == "" {
		return nil, errors.New("media task 存储目录不能为空")
	}
	if err := os.MkdirAll(filepath.Join(dir, "files"), 0o700); err != nil {
		return nil, err
	}
	_ = os.Chmod(dir, 0o700)
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	dbPath := filepath.Join(abs, "tasks.sqlite3")
	slashPath := filepath.ToSlash(dbPath)
	if !strings.HasPrefix(slashPath, "/") {
		slashPath = "/" + slashPath
	}
	u := url.URL{Scheme: "file", Path: slashPath, RawQuery: "_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)"}
	dsn := u.String()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// 单连接 + Store.mu 串行化写操作；WAL 下读写互不阻塞且连接在 Close 时统一释放。
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	s := &store{db: db, path: dbPath}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := s.init(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	if dbPath != "" {
		_ = os.Chmod(dbPath, 0o600)
	}
	return s, nil
}

func (s *store) init(ctx context.Context) error {
	var mode string
	if err := s.db.QueryRowContext(ctx, "PRAGMA journal_mode=WAL").Scan(&mode); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, taskSchema)
	return err
}

func (s *store) close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.db.Close()
}

func scanTask(row interface{ Scan(...any) error }) (*Task, error) {
	t := &Task{}
	var progress sql.NullInt64
	err := row.Scan(
		&t.ID, &t.Status, &t.Model, &t.RequestedModelName, &t.ResolvedModelID, &t.RoutePath,
		&t.RequestedKeyName, &t.Workspace, &t.CallerType, &t.OwnerID, &t.AccessKeyID, &t.Seconds, &t.Size, &progress,
		&t.CreatedAt, &t.UpdatedAt, &t.CompletedAt, &t.ExpiresAt, &t.ContentExpiresAt, &t.ResultFile, &t.ResultMIME,
		&t.ResultBytes, &t.ErrorCode, &t.ErrorStage, &t.ErrorMessage, &t.IdempotencyKey, &t.RequestDigest,
		&t.PayloadJSON, &t.TimeoutSeconds, &t.ResultTTLSeconds,
	)
	if err != nil {
		return nil, err
	}
	if progress.Valid {
		v := int(progress.Int64)
		t.Progress = &v
	}
	return t, nil
}

func (s *store) get(id string) (*Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row := s.db.QueryRow(`SELECT `+taskColumns+` FROM media_tasks WHERE id = ?`, id)
	t, err := scanTask(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return t, err
}

type insertOutcome int

const (
	insertCreated insertOutcome = iota
	insertReplay
)

// insertNew 在互斥锁内完成幂等检查、有界队列与 owner 配额检查以及插入。
func (s *store) insertNew(t *Task, maxQueued, maxActivePerOwner int, maxPayloadStoreBytes int64) (*Task, insertOutcome, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if t.IdempotencyKey != "" {
		row := s.db.QueryRow(`SELECT `+taskColumns+` FROM media_tasks WHERE caller_type=? AND owner_id=? AND idempotency_key=?`,
			t.CallerType, t.OwnerID, t.IdempotencyKey)
		existing, err := scanTask(row)
		if err == nil {
			if existing.RequestDigest != t.RequestDigest {
				return nil, 0, ErrIdempotencyConflict
			}
			// 若旧任务记录已过期，删除旧记录并允许同 key 重新创建新任务。
			if existing.ExpiresAt > t.CreatedAt {
				return existing, insertReplay, nil
			}
			_ = s.deleteRowAndFileLocked(existing.ID, existing.ResultFile)
		} else if !errors.Is(err, sql.ErrNoRows) {
			return nil, 0, err
		}
	}

	var queuedCount int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM media_tasks WHERE status = ?`, StatusQueued).Scan(&queuedCount); err != nil {
		return nil, 0, err
	}
	if maxQueued > 0 && queuedCount >= maxQueued {
		return nil, 0, ErrQueueFull
	}
	if maxActivePerOwner > 0 {
		var activeCount int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM media_tasks WHERE caller_type=? AND owner_id=? AND status IN (?, ?)`,
			t.CallerType, t.OwnerID, StatusQueued, StatusInProgress).Scan(&activeCount); err != nil {
			return nil, 0, err
		}
		if activeCount >= maxActivePerOwner {
			return nil, 0, ErrOwnerLimit
		}
	}
	if maxPayloadStoreBytes > 0 {
		var usedBytes int64
		if err := s.db.QueryRow(`SELECT COALESCE(SUM(LENGTH(payload_json)), 0) FROM media_tasks WHERE expires_at > ?`, t.CreatedAt).Scan(&usedBytes); err != nil {
			return nil, 0, err
		}
		if usedBytes+int64(len(t.PayloadJSON)) > maxPayloadStoreBytes {
			return nil, 0, ErrStorageFull
		}
	}

	for attempt := 0; attempt < 4; attempt++ {
		id, err := newTaskID()
		if err != nil {
			return nil, 0, err
		}
		t.ID = id
		_, err = s.db.Exec(`INSERT INTO media_tasks (`+taskColumns+`) VALUES (`+placeholders(strings.Count(taskColumns, ",")+1)+`)`, t.execArgs()...)
		if err == nil {
			return t, insertCreated, nil
		}
		if !strings.Contains(err.Error(), "UNIQUE constraint failed") {
			return nil, 0, err
		}
	}
	return nil, 0, fmt.Errorf("生成唯一任务 ID 失败")
}

func placeholders(n int) string {
	return strings.TrimRight(strings.Repeat("?,", n), ",")
}

func (t *Task) execArgs() []any {
	var progress any
	if t.Progress != nil {
		progress = *t.Progress
	}
	return []any{
		t.ID, t.Status, t.Model, t.RequestedModelName, t.ResolvedModelID, t.RoutePath,
		t.RequestedKeyName, t.Workspace, t.CallerType, t.OwnerID, t.AccessKeyID, t.Seconds, t.Size, progress,
		t.CreatedAt, t.UpdatedAt, t.CompletedAt, t.ExpiresAt, t.ContentExpiresAt, t.ResultFile, t.ResultMIME,
		t.ResultBytes, t.ErrorCode, t.ErrorStage, t.ErrorMessage, t.IdempotencyKey, t.RequestDigest,
		t.PayloadJSON, t.TimeoutSeconds, t.ResultTTLSeconds,
	}
}

// claimNextQueued 原子地领取最早的一条 queued 任务并转为 in_progress。
func (s *store) claimNextQueued(now int64) (*Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var id string
	err := s.db.QueryRow(`SELECT id FROM media_tasks WHERE status = ? ORDER BY created_at ASC, id ASC LIMIT 1`, StatusQueued).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	res, err := s.db.Exec(`UPDATE media_tasks SET status = ?, progress = NULL, updated_at = ? WHERE id = ? AND status = ?`,
		StatusInProgress, now, id, StatusQueued)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return nil, nil
	}
	row := s.db.QueryRow(`SELECT `+taskColumns+` FROM media_tasks WHERE id = ?`, id)
	return scanTask(row)
}

// markCompletedLocked 调用方必须已持有 s.mu。
func (s *store) markCompletedLocked(id string, fileName, mime string, size int64, contentExpiresAt, now int64) (bool, error) {
	res, err := s.db.Exec(`UPDATE media_tasks SET status=?, progress=100, completed_at=?, updated_at=?, content_expires_at=?,
		result_file=?, result_mime=?, result_bytes=?, error_code='', error_stage='', error_message=''
		WHERE id=? AND status=?`, StatusCompleted, now, now, contentExpiresAt, fileName, mime, size, id, StatusInProgress)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

func (s *store) markFailed(id string, code, stage, message string, now int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`UPDATE media_tasks SET status=?, progress=NULL, updated_at=?, error_code=?, error_stage=?, error_message=?,
		content_expires_at=0, result_file='', result_bytes=0
		WHERE id=? AND status IN (?, ?)`,
		StatusFailed, now, code, stage, message, id, StatusQueued, StatusInProgress)
	return err
}

func (s *store) clearResultRowLocked(id string) error {
	_, err := s.db.Exec(`UPDATE media_tasks SET result_file='', result_bytes=0, content_expires_at=0 WHERE id=?`, id)
	return err
}

func (s *store) deleteRowAndFileLocked(id, resultFile string) error {
	if resultFile != "" {
		_ = os.Remove(s.filePath(resultFile))
	}
	_, err := s.db.Exec(`DELETE FROM media_tasks WHERE id=?`, id)
	return err
}

func (s *store) filePath(name string) string {
	// 只接受纯文件名（绝不接受路径分隔符），杜绝路径穿越。
	if name != filepath.Base(name) || strings.ContainsAny(name, `/\`) || name == "." || name == ".." {
		return ""
	}
	return filepath.Join(s.filesDir(), name)
}

func (s *store) filesDir() string {
	return filepath.Join(filepath.Dir(s.path), "files")
}

func (s *store) markInterruptedAtStartup(now int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT id, result_file FROM media_tasks WHERE status = ?`, StatusInProgress)
	if err != nil {
		return err
	}
	type item struct{ id, file string }
	var items []item
	for rows.Next() {
		var it item
		if err := rows.Scan(&it.id, &it.file); err == nil {
			items = append(items, it)
		}
	}
	_ = rows.Close()
	for _, it := range items {
		if it.file != "" {
			if p := s.filePath(it.file); p != "" {
				_ = os.Remove(p)
			}
		}
	}
	_, err = s.db.Exec(`UPDATE media_tasks SET status=?, progress=NULL, result_file='', result_bytes=0, content_expires_at=0,
		error_code='interrupted', error_stage='interrupted', updated_at=?,
		error_message='服务中断导致上游生成结果未知；为防止重复扣费不会自动重新提交'
		WHERE status=?`, StatusFailed, now, StatusInProgress)
	return err
}
