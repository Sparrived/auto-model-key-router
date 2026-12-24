package mediatask

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sparrived/auto-model-key-router/internal/mediaadapter"
)

func validMP4Bytes() []byte {
	return []byte{0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm', 0, 0, 0, 0, 'i', 's', 'o', 'm'}
}

func waitStatus(t *testing.T, m *Manager, id string, targets ...string) *Task {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		got, err := m.Get(id)
		if err != nil {
			t.Fatalf("Get(%s): %v", id, err)
		}
		for _, want := range targets {
			if got.Status == want {
				return got
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	got, _ := m.Get(id)
	t.Fatalf("任务 %s 未在规定时间内进入状态 %v（当前 %+v）", id, targets, got)
	return nil
}

func baseSubmit(model string, owner string) SubmitInput {
	return SubmitInput{
		Model: model, RequestedModelName: model, ResolvedModelID: model,
		RoutePath: "videos", Workspace: "default", CallerType: "access_key", OwnerID: owner, AccessKeyID: owner,
		Seconds: "4", PayloadJSON: []byte(`{"prompt":"hello"}`),
		TimeoutSeconds: 2, ResultTTLSeconds: 60, TaskTTLSeconds: 300,
	}
}

func TestManagerBasicFlowAndContentOwnership(t *testing.T) {
	m, err := New(Options{
		Dir: t.TempDir(), Workers: 1, QueueCapacity: 4,
		Executor: ExecutorFunc(func(ctx context.Context, task *Task) (*ExecutionOutput, error) {
			return &ExecutionOutput{Data: validMP4Bytes(), MIME: "video/mp4"}, nil
		}),
	})
	if err != nil {
		t.Fatalf("New manager failed: %v", err)
	}
	defer m.Close()

	in := baseSubmit("alias-video", "ak-1")
	in.IdempotencyKey = "idem-1"
	task, replay, err := m.Submit(in)
	if err != nil || replay {
		t.Fatalf("submit failed: replay=%v err=%v", replay, err)
	}
	done := waitStatus(t, m, task.ID, StatusCompleted)
	if done.Progress == nil || *done.Progress != 100 || done.ResultMIME != "video/mp4" {
		t.Fatalf("completed 元数据错误: %+v", done)
	}
	f, size, mimeType, err := m.OpenContent(task.ID)
	if err != nil {
		t.Fatalf("OpenContent: %v", err)
	}
	_ = f.Close()
	if size <= 0 || mimeType != "video/mp4" {
		t.Fatalf("content metadata wrong: size=%d mime=%s", size, mimeType)
	}

	// 数据库文件中不得出现签名 URL query 或凭据字样（执行器返回字节后上游 URL 从不落库）。
	dbBytes, err := os.ReadFile(m.store.path)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"token=", "X-Amz-Signature", "Bearer ", "api_key"} {
		if bytes.Contains(dbBytes, []byte(forbidden)) {
			t.Fatalf("数据库中不应持久化敏感片段 %q", forbidden)
		}
	}

	if m.CanAccess(done, "access_key", "ak-other", false) {
		t.Fatal("其他 AccessKey 不应能访问任务")
	}
	if !m.CanAccess(done, "access_key", "ak-1", false) || !m.CanAccess(done, "local", "local", true) {
		t.Fatal("所有者与完整本地凭据应能访问")
	}
}

func TestManagerQueueBoundAndOwnerLimit(t *testing.T) {
	release := make(chan struct{})
	var started atomic.Int32
	m, err := New(Options{
		Dir: t.TempDir(), Workers: 1, QueueCapacity: 1, MaxActivePerOwner: 10,
		Executor: ExecutorFunc(func(ctx context.Context, task *Task) (*ExecutionOutput, error) {
			started.Add(1)
			select {
			case <-release:
				return &ExecutionOutput{Data: validMP4Bytes()}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	in1 := baseSubmit("m", "ak-1")
	t1, _, err := m.Submit(in1)
	if err != nil {
		t.Fatal(err)
	}
	waitStatus(t, m, t1.ID, StatusInProgress) // worker 已占住唯一 worker

	in2 := baseSubmit("m", "ak-1")
	t2, _, err := m.Submit(in2)
	if err != nil {
		t.Fatal(err)
	}
	// 队列容量 1 已被 t2 占用，再提交应明确报队列满（429），不静默丢弃也不无限堆内存。
	_, _, err3 := m.Submit(baseSubmit("m", "ak-1"))
	var ae *mediaadapter.Error
	if !errors.As(err3, &ae) || ae.Status != 429 || ae.Code != "task_queue_full" {
		t.Fatalf("队列满应返回 429 task_queue_full，实得 %v", err3)
	}
	if started.Load() != 1 {
		t.Fatalf("队列满时不应提前启动更多上游任务: %d", started.Load())
	}
	close(release)
	waitStatus(t, m, t2.ID, StatusCompleted)
	waitStatus(t, m, t1.ID, StatusCompleted)
}

func TestManagerOwnerActiveLimit(t *testing.T) {
	release := make(chan struct{})
	m, _ := New(Options{
		Dir: t.TempDir(), Workers: 2, MaxActivePerOwner: 1,
		Executor: ExecutorFunc(func(ctx context.Context, task *Task) (*ExecutionOutput, error) {
			<-release
			return &ExecutionOutput{Data: validMP4Bytes()}, nil
		}),
	})
	defer m.Close()
	defer close(release)

	if _, _, err := m.Submit(baseSubmit("m", "ak-1")); err != nil {
		t.Fatal(err)
	}
	// 同一 owner 已有 1 个在途/排队任务，第二个被限流；另一个 owner 不受影响。
	if _, _, err := m.Submit(baseSubmit("m", "ak-1")); err == nil {
		t.Fatal("同一 owner 超出 MaxActivePerOwner 应拒绝")
	}
	if _, _, err := m.Submit(baseSubmit("m", "ak-2")); err != nil {
		t.Fatalf("不同 owner 不应互相挤占配额: %v", err)
	}
}

func TestManagerIdempotencyConcurrentAndConflict(t *testing.T) {
	var execCount atomic.Int32
	m, _ := New(Options{
		Dir: t.TempDir(), Workers: 4,
		Executor: ExecutorFunc(func(ctx context.Context, task *Task) (*ExecutionOutput, error) {
			execCount.Add(1)
			time.Sleep(30 * time.Millisecond)
			return &ExecutionOutput{Data: validMP4Bytes()}, nil
		}),
	})
	defer m.Close()

	const n = 12
	ids := make([]string, n)
	replays := make([]bool, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			in := baseSubmit("m", "ak-1")
			in.IdempotencyKey = "same-key"
			task, replay, err := m.Submit(in)
			if err != nil {
				t.Errorf("Submit: %v", err)
				return
			}
			ids[idx] = task.ID
			replays[idx] = replay
		}(i)
	}
	wg.Wait()
	for i := 1; i < n; i++ {
		if ids[i] != ids[0] {
			t.Fatalf("并发相同 Idempotency-Key 产生了不同任务: %v", ids)
		}
	}
	waitStatus(t, m, ids[0], StatusCompleted)
	time.Sleep(50 * time.Millisecond)
	if execCount.Load() != 1 {
		t.Fatalf("幂等并发只应执行 1 次上游生成，实得 %d", execCount.Load())
	}

	// 同 key 不同请求摘要 -> 409 冲突。
	inDiff := baseSubmit("m", "ak-1")
	inDiff.IdempotencyKey = "same-key"
	inDiff.PayloadJSON = []byte(`{"prompt":"different prompt"}`)
	if _, _, err := m.Submit(inDiff); err == nil {
		t.Fatal("相同 Idempotency-Key 不同请求体应冲突")
	} else {
		var ae *mediaadapter.Error
		if !errors.As(err, &ae) || ae.Status != 409 || ae.Code != "idempotency_conflict" {
			t.Fatalf("冲突应返回 409 idempotency_conflict: %v", err)
		}
	}

	// 不同调用者使用同一 Idempotency-Key 互不冲突。
	other := baseSubmit("m", "ak-2")
	other.IdempotencyKey = "same-key"
	taskOther, replayOther, err := m.Submit(other)
	if err != nil || replayOther || taskOther.ID == ids[0] {
		t.Fatalf("不同调用者的同名 Idempotency-Key 应独立: task=%+v replay=%v err=%v", taskOther, replayOther, err)
	}
	waitStatus(t, m, taskOther.ID, StatusCompleted)
}

func TestManagerTimeoutFailureAndNoRetry(t *testing.T) {
	var calls atomic.Int32
	m, _ := New(Options{
		Dir: t.TempDir(), Workers: 1,
		Executor: ExecutorFunc(func(ctx context.Context, task *Task) (*ExecutionOutput, error) {
			calls.Add(1)
			if task.Model == "timeout-model" {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return nil, mediaadapter.NewError(502, "media_result_not_found", mediaadapter.StageMediaParse, "上游无图片/视频结果")
		}),
	})
	defer m.Close()

	inT := baseSubmit("timeout-model", "ak-1")
	inT.TimeoutSeconds = 0.15
	tt, _, _ := m.Submit(inT)
	gotT := waitStatus(t, m, tt.ID, StatusFailed)
	if gotT.ErrorCode != "task_timeout" || gotT.ErrorStage != mediaadapter.StageTaskTimeout {
		t.Fatalf("超时应标记 task_timeout: %+v", gotT)
	}

	inF := baseSubmit("fail-model", "ak-1")
	tf, _, _ := m.Submit(inF)
	gotF := waitStatus(t, m, tf.ID, StatusFailed)
	if gotF.ErrorCode != "media_result_not_found" || gotF.ErrorStage != mediaadapter.StageMediaParse {
		t.Fatalf("失败阶段/代码未保留: %+v", gotF)
	}
	time.Sleep(50 * time.Millisecond)
	if calls.Load() != 2 {
		t.Fatalf("失败/超时的任务不得自动重投产生二次费用: calls=%d", calls.Load())
	}
}

func TestManagerRestartRecoveryAndOrphanCleanup(t *testing.T) {
	dir := t.TempDir()
	filesDir := filepath.Join(dir, "files")
	_ = os.MkdirAll(filesDir, 0o700)
	// 制造上次异常退出残留的孤儿 .part 文件。
	orphanPart := filepath.Join(filesDir, "video_amkr_deadbeef.mp4.part")
	if err := os.WriteFile(orphanPart, []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	leftoverFile := filepath.Join(filesDir, "video_amkr_running.mp4")
	_ = os.WriteFile(leftoverFile, validMP4Bytes(), 0o600)

	s, err := openStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	running := &Task{
		ID: "video_amkr_running", Status: StatusInProgress, Model: "m", RequestedModelName: "m",
		ResolvedModelID: "m", RoutePath: "videos", Workspace: "default", CallerType: "local", OwnerID: "local",
		CreatedAt: now - 10, UpdatedAt: now - 5, ExpiresAt: now + 3600, ResultFile: "video_amkr_running.mp4",
		PayloadJSON: []byte(`{"prompt":"running"}`), TimeoutSeconds: 10, ResultTTLSeconds: 60,
	}
	queued := &Task{
		ID: "video_amkr_queued01", Status: StatusQueued, Model: "m", RequestedModelName: "m",
		ResolvedModelID: "m", RoutePath: "videos", Workspace: "default", CallerType: "local", OwnerID: "local",
		CreatedAt: now, UpdatedAt: now, ExpiresAt: now + 3600,
		PayloadJSON: []byte(`{"prompt":"queued"}`), TimeoutSeconds: 10, ResultTTLSeconds: 60,
	}
	for _, task := range []*Task{running, queued} {
		if _, _, err := s.insertNew(task, 100, 100, 1<<30); err != nil {
			t.Fatalf("seed insert: %v", err)
		}
	}
	_ = s.close()

	var mu sync.Mutex
	var executed []string
	m, err := New(Options{
		Dir: dir, Workers: 1,
		Executor: ExecutorFunc(func(ctx context.Context, task *Task) (*ExecutionOutput, error) {
			mu.Lock()
			executed = append(executed, task.ID)
			mu.Unlock()
			return &ExecutionOutput{Data: validMP4Bytes()}, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	waitStatus(t, m, queued.ID, StatusCompleted)
	gotRunning, err := m.Get(running.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotRunning.Status != StatusFailed || gotRunning.ErrorCode != "interrupted" || gotRunning.ErrorStage != mediaadapter.StageInterrupted {
		t.Fatalf("重启时 in_progress 应标记为 interrupted 失败: %+v", gotRunning)
	}
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if len(executed) != 1 || executed[0] != queued.ID {
		t.Fatalf("重启后只能执行未开始的 queued 任务，绝不能重投 in_progress: %v", executed)
	}
	if _, err := os.Stat(orphanPart); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("启动后孤儿 .part 临时文件应被清理")
	}
	if _, err := os.Stat(leftoverFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("中断任务的残留文件应被清理")
	}
}

func TestManagerResultAndRecordExpiry(t *testing.T) {
	var clockMu sync.Mutex
	current := time.Now()
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return current
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		current = current.Add(d)
		clockMu.Unlock()
	}

	m, err := New(Options{
		Dir: t.TempDir(), Workers: 1, Clock: clock,
		Executor: ExecutorFunc(func(ctx context.Context, task *Task) (*ExecutionOutput, error) {
			return &ExecutionOutput{Data: validMP4Bytes()}, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	in := baseSubmit("m", "ak-1")
	in.ResultTTLSeconds = 10
	in.TaskTTLSeconds = 30
	task, _, err := m.Submit(in)
	if err != nil {
		t.Fatal(err)
	}
	waitStatus(t, m, task.ID, StatusCompleted)

	advance(11 * time.Second)
	if _, _, _, err := m.OpenContent(task.ID); !errors.Is(err, ErrResultExpired) {
		t.Fatalf("结果过期后 OpenContent 应返回 ErrResultExpired，实得 %v", err)
	}
	m.cleanupExpiredLocked(m.now().Unix())
	entries, _ := os.ReadDir(m.spoolDir)
	if len(entries) != 0 {
		t.Fatalf("过期清理后 spool 目录不应残留文件: %v", entries)
	}

	advance(25 * time.Second) // 总计 36s > taskTTL 30s
	m.cleanupExpiredLocked(m.now().Unix())
	if _, err := m.Get(task.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("超过任务 TTL 后记录应被清除: %v", err)
	}
}
