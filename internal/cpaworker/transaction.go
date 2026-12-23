package cpaworker

import (
	"context"
	"crypto/rand"
	"errors"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"time"
)

var (
	ErrUpdateDeferred   = errors.New("托管实例未确认空闲或无法安全恢复，已延后更新")
	ErrUpdateRolledBack = errors.New("Worker 更新验证失败，已恢复原运行集合并隔离候选")
	ErrRecoveryRequired = errors.New("Worker 恢复未完成；请停止调度，检查目录权限、磁盘、事务记录和旧版摘要，修复后重启 AMKR")
)

// 运行意图只记录本宿主拥有的原运行 ID 和端口。密钥仅在本次内存或下次启动配置中取得。
type intent struct {
	ID   string `json:"id"`
	Port int    `json:"port"`
}
type updateJournal struct {
	Phase       string            `json:"phase"`
	Old         componentManifest `json:"old"`
	Target      Candidate         `json:"target"`
	Running     []intent          `json:"running"`
	Rollback    bool              `json:"rollback"`
	HadManifest bool              `json:"had_manifest"`
}

func (m *Manager) beginMaintenance(requireStopped bool, digest string) ([]Spec, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.maintaining || m.closed || m.recoveryRequired || requireStopped && m.componentBusyLocked() {
		return nil, ErrComponentBusy
	}
	var specs []Spec
	for id, p := range m.instances {
		switch p.status.State {
		case "running":
			s := p.spec
			if p.process == nil || p.stdin == nil || p.done == nil || p.digest != digest || s.ID != id || s.Port != p.port || !ValidID(id) || s.ManagementKey == "" || s.APIKey == "" {
				return nil, ErrUpdateDeferred
			}
			specs = append(specs, s)
		case "stopped", "failed":
			if p.process != nil {
				return nil, ErrUpdateDeferred
			}
		default:
			return nil, ErrUpdateDeferred
		}
	}
	sort.Slice(specs, func(i, j int) bool { return specs[i].ID < specs[j].ID })
	m.maintaining = true
	return specs, nil
}

func (m *Manager) endMaintenance(failed bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.maintaining = false
	m.recoveryRequired = failed
}

// 只通过原进程控制管道发送 EOF。关闭超时不强杀，保留事务阻止覆盖仍在使用的程序。
func (m *Manager) stopGroup(specs []Spec) error {
	m.mu.Lock()
	var waiting []chan struct{}
	for _, s := range specs {
		p := m.instances[s.ID]
		if p == nil || p.process == nil {
			continue
		}
		if p.spec != s {
			m.mu.Unlock()
			return ErrRecoveryRequired
		}
		p.status.State = "stopping"
		m.record(s.ID, "组件维护：等待进程退出")
		p.stdin.Close()
		waiting = append(waiting, p.done)
	}
	m.mu.Unlock()
	deadline := time.NewTimer(12 * time.Second)
	defer deadline.Stop()
	for _, done := range waiting {
		select {
		case <-done:
		case <-deadline.C:
			return ErrRecoveryRequired
		}
	}
	return nil
}

// 管理面只检查身份和授权；空账号、上游模型不可用均不构成回滚理由。
func (m *Manager) healthy(ctx context.Context, specs []Spec) bool {
	for _, s := range specs {
		addr := "127.0.0.1:" + strconv.Itoa(s.Port)
		tr := &http.Transport{DisableKeepAlives: true, DisableCompression: true, DialContext: func(ctx context.Context, _, address string) (net.Conn, error) {
			return m.DialWorker(ctx, s.ID, address)
		}}
		client := http.Client{Timeout: 2 * time.Second, Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		r, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/v8/management/credentials", nil)
		r.Header.Set("Authorization", "Bearer "+s.ManagementKey)
		resp, err := client.Do(r)
		if err != nil {
			return false
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || m.Status(s.ID).State != "running" {
			return false
		}
	}
	return ctx.Err() == nil
}

func (m *Manager) verifyGroup(ctx context.Context, specs []Spec) error {
	if len(specs) == 0 {
		return m.selfTest(ctx)
	}
	for _, s := range specs {
		if err := m.start(ctx, s, nil, true); err != nil {
			return err
		}
	}
	return m.observe(ctx, specs)
}

func (m *Manager) observe(ctx context.Context, specs []Spec) error {
	for i := 0; i < 3; i++ {
		if i > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(m.stablePeriod / 2):
			}
		}
		if !m.healthy(ctx, specs) {
			return errors.New("Worker 稳定期管理探测失败")
		}
	}
	return nil
}

func (m *Manager) selfTest(ctx context.Context) error {
	root, err := os.MkdirTemp(filepath.Dir(m.binary), ".amkr-worker-check-*")
	if err != nil {
		return errFile
	}
	defer os.RemoveAll(root)
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return ErrUpdateDeferred
	}
	spec := Spec{ID: "selftest", Port: listener.Addr().(*net.TCPAddr).Port, APIKey: rand.Text() + rand.Text(), ManagementKey: rand.Text() + rand.Text()}
	listener.Close()
	test := New(m.binary, root)
	test.stablePeriod = m.stablePeriod
	test.maintaining = true
	defer test.Close()
	return test.verifyGroup(ctx, []Spec{spec})
}

func (m *Manager) coordinate(ctx context.Context, staged string, local componentManifest, candidate Candidate, rollback bool, drain func(context.Context) (func(), error)) (err error) {
	specs, err := m.beginMaintenance(drain == nil, local.Current.Digest)
	if err != nil {
		return err
	}
	defer func() { m.endMaintenance(errors.Is(err, ErrRecoveryRequired)) }()
	if !validRecord(candidate) || candidate.Digest == local.Current.Digest || !safeDir(filepath.Dir(m.binary)) || filepath.Dir(staged) != filepath.Dir(m.binary) {
		return errFile
	}
	check := m.preflight
	if check == nil {
		check = preflightDisk
	}
	if check(filepath.Dir(m.binary)) != nil {
		return ErrUpdateDeferred
	}
	if d, e := localDigest(staged); e != nil || d != candidate.Digest {
		return errFile
	}
	if d, e := localDigest(m.binary); e != nil || d != local.Current.Digest || d == "" && len(specs) != 0 {
		return ErrUpdateDeferred
	}
	if _, e := os.Lstat(m.journalPath()); !os.IsNotExist(e) {
		return ErrRecoveryRequired
	}
	var saved componentManifest
	readErr := readState(m.manifestPath(), &saved)
	if readErr != nil && !errors.Is(readErr, fs.ErrNotExist) || readErr == nil && saved.Current.Digest != local.Current.Digest {
		return errFile
	}
	if len(specs) == 0 && local.Current.Digest != "" && m.selfTest(ctx) != nil {
		return ErrUpdateDeferred
	}
	if readErr == nil && !validRecord(saved.Current) {
		return errFile
	}
	j := updateJournal{Phase: "prepared", Old: local, Target: candidate, Rollback: rollback, HadManifest: readErr == nil}
	for _, s := range specs {
		j.Running = append(j.Running, intent{s.ID, s.Port})
	}
	// 下载已由调用方完成。先建可恢复的同盘备份并持久化意图，确认写入能力才请求排空。
	if err = m.retain(local.Current); err != nil {
		return err
	}
	if err = writeState(m.journalPath(), j); err != nil {
		if _, e := os.Lstat(m.journalPath()); !os.IsNotExist(e) {
			return ErrRecoveryRequired
		}
		m.prune(local, local)
		return err
	}
	if drain != nil {
		release, e := drain(ctx)
		if release != nil {
			defer release()
		}
		if e != nil || release == nil {
			return m.cancelBeforeStop(j)
		}
	}
	if d, e := localDigest(staged); e != nil || d != candidate.Digest || !m.healthy(ctx, specs) {
		return m.cancelBeforeStop(j)
	}
	if d, e := localDigest(m.binary); e != nil || d != local.Current.Digest || ctx.Err() != nil {
		return m.cancelBeforeStop(j)
	}
	if err = m.stopGroup(specs); err != nil {
		return err
	}
	j.Phase = "switching"
	if writeState(m.journalPath(), j) != nil || m.switchComponent(ctx, staged, local, candidate) != nil {
		return m.restore(j, specs, false)
	}
	j.Phase = "verifying"
	if writeState(m.journalPath(), j) != nil || m.verifyGroup(ctx, specs) != nil || m.commit(ctx, j, specs) != nil {
		return m.restore(j, specs, true)
	}
	return nil
}

func (m *Manager) cancelBeforeStop(j updateJournal) error {
	if m.finishJournal() != nil {
		return ErrRecoveryRequired
	}
	m.prune(j.Old, j.Old)
	return ErrUpdateDeferred
}

// 最后一层保护仍拒绝任何正在使用组件的实例，不以调度器的判断替代底层保护。
func (m *Manager) switchComponent(ctx context.Context, staged string, local componentManifest, candidate Candidate) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.maintaining || m.componentBusyLocked() {
		return ErrComponentBusy
	}
	if d, e := localDigest(m.binary); e != nil || d != local.Current.Digest {
		return errFile
	}
	if local.Current.Digest != "" {
		if d, e := localDigest(m.backup(local.Current)); e != nil || d != local.Current.Digest {
			return errFile
		}
	}
	if d, e := localDigest(staged); e != nil || d != candidate.Digest {
		return errFile
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return replaceBinary(staged, m.binary, local.Current.Digest, candidate.Digest)
}

func (m *Manager) finishJournal() error {
	if os.Remove(m.journalPath()) != nil {
		return ErrRecoveryRequired
	}
	return syncParent(m.binary)
}

func (m *Manager) commit(ctx context.Context, j updateJournal, specs []Spec) error {
	if d, err := localDigest(m.binary); err != nil || d != j.Target.Digest {
		return errFile
	}
	next := j.Old.with(j.Target)
	if m.commitCheck != nil {
		if err := m.commitCheck(); err != nil {
			return err
		}
	}
	if err := m.saveManifest(next); err != nil {
		return err
	}
	if j.Rollback && writeState(m.quarantinePath(), j.Old.Current) != nil {
		return errFile
	}
	m.mu.Lock()
	if m.closed || ctx.Err() != nil {
		m.mu.Unlock()
		return ErrUpdateDeferred
	}
	for _, s := range specs {
		if p := m.instances[s.ID]; p == nil || p.status.State != "running" || p.spec != s {
			m.mu.Unlock()
			return ErrUpdateDeferred
		}
	}
	j.Phase = "committed"
	err := writeState(m.journalPath(), j)
	if err == nil {
		for _, s := range specs {
			m.record(s.ID, "组件切换和稳定观察通过")
		}
	}
	m.mu.Unlock()
	if err != nil {
		return err
	}
	if err = m.finishJournal(); err != nil {
		return err
	}
	m.prune(j.Old, next)
	return nil
}

// 任一未提交阶段按旧集合恢复；恢复不受原 HTTP 请求取消影响，不覆盖任何 auth 文件。
func (m *Manager) restore(j updateJournal, specs []Spec, switched bool) error {
	if err := m.stopGroup(specs); err != nil {
		return err
	}
	d, err := localDigest(m.binary)
	if err != nil || d != j.Target.Digest && d != j.Old.Current.Digest {
		return ErrRecoveryRequired
	}
	switched = switched || d == j.Target.Digest
	j.Phase = "restoring"
	if switched {
		j.Phase = "reverting"
	}
	// 即使磁盘写满，也优先恢复文件和原进程；上一阶段日志仍足以重试。
	_ = writeState(m.journalPath(), j)
	if d == j.Target.Digest {
		if j.Old.Current.Digest == "" {
			if os.Remove(m.binary) != nil {
				return ErrRecoveryRequired
			}
		} else {
			staged, e := m.stageBackup(j.Old.Current)
			if e != nil {
				return ErrRecoveryRequired
			}
			defer os.Remove(staged)
			if replaceBinary(staged, m.binary, j.Target.Digest, j.Old.Current.Digest) != nil {
				return ErrRecoveryRequired
			}
		}
		if syncParent(m.binary) != nil {
			return ErrRecoveryRequired
		}
	}
	if d, e := localDigest(m.binary); e != nil || d != j.Old.Current.Digest {
		return ErrRecoveryRequired
	}
	stateOK := true
	if j.HadManifest {
		var present componentManifest
		readErr := readState(m.manifestPath(), &present)
		switch {
		case errors.Is(readErr, fs.ErrNotExist), readErr == nil && present.Current.Digest == j.Target.Digest:
			stateOK = m.saveManifest(j.Old) == nil
		case readErr != nil || present.Current.Digest != j.Old.Current.Digest:
			stateOK = false
		}
	} else {
		var v componentManifest
		if e := readState(m.manifestPath(), &v); e == nil {
			if v.Current.Digest != j.Target.Digest || os.Remove(m.manifestPath()) != nil {
				stateOK = false
			}
		} else if !os.IsNotExist(e) {
			stateOK = false
		}
	}
	if switched && writeState(m.quarantinePath(), j.Target) != nil {
		stateOK = false
	}
	if len(specs) > 0 {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if m.verifyGroup(ctx, specs) != nil {
			_ = m.stopGroup(specs)
			return ErrRecoveryRequired
		}
	} else if j.Old.Current.Digest != "" && switched {
		ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
		defer cancel()
		if m.selfTest(ctx) != nil {
			return ErrRecoveryRequired
		}
	}
	if !stateOK {
		return ErrRecoveryRequired
	}
	if m.finishJournal() != nil {
		return ErrRecoveryRequired
	}
	m.prune(j.Old, j.Old)
	if switched {
		return ErrUpdateRolledBack
	}
	return ErrUpdateDeferred
}

// RecoverUpdate 必须早于 auto_start。无法绑定恢复来源时保持日志并阻止盲目拉起。
func (m *Manager) RecoverUpdate(ctx context.Context, specs []Spec) (handled bool, err error) {
	if !componentLock.TryLock() {
		return true, ErrComponentBusy
	}
	defer componentLock.Unlock()
	var j updateJournal
	if e := readState(m.journalPath(), &j); os.IsNotExist(e) {
		return false, nil
	} else if e != nil {
		m.mu.Lock()
		m.recoveryRequired = true
		m.mu.Unlock()
		return true, ErrRecoveryRequired
	}
	if _, e := m.beginMaintenance(true, ""); e != nil {
		return true, e
	}
	defer func() { m.endMaintenance(err != nil) }()
	if !safeDir(filepath.Dir(m.binary)) || !validRecord(j.Target) || j.Target.Digest == j.Old.Current.Digest || len(j.Old.History) > 3 {
		return true, ErrRecoveryRequired
	}
	if !validRecord(j.Old.Current) && (j.Old.Current != (Candidate{}) || len(j.Running) > 0 || j.HadManifest) {
		return true, ErrRecoveryRequired
	}
	if j.Old.Previous != (Candidate{}) && !validRecord(j.Old.Previous) {
		return true, ErrRecoveryRequired
	}
	for _, v := range j.Old.History {
		if !validRecord(v) {
			return true, ErrRecoveryRequired
		}
	}
	var running []Spec
	used := map[string]bool{}
	for _, i := range j.Running {
		if used[i.ID] || !ValidID(i.ID) {
			return true, ErrRecoveryRequired
		}
		for _, s := range specs {
			if s.ID == i.ID && s.Port == i.Port && s.ManagementKey != "" && s.APIKey != "" {
				running = append(running, s)
				used[i.ID] = true
				break
			}
		}
		if !used[i.ID] {
			return true, ErrRecoveryRequired
		}
	}
	switch j.Phase {
	case "committed":
		if d, e := localDigest(m.binary); e == nil && d == j.Target.Digest && m.verifyGroup(ctx, running) == nil && m.commit(ctx, j, running) == nil {
			return true, nil
		}
	case "prepared", "switching", "verifying", "reverting", "restoring":
	default:
		return true, ErrRecoveryRequired
	}
	e := m.restore(j, running, j.Phase == "verifying" || j.Phase == "reverting" || j.Phase == "committed")
	if errors.Is(e, ErrUpdateRolledBack) || errors.Is(e, ErrUpdateDeferred) {
		return true, nil
	}
	return true, e
}
