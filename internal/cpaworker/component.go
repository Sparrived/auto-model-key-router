package cpaworker

import (
	"context"
	"errors"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"sync"

	"github.com/Sparrived/auto-model-key-router/internal/updatecheck"
)

type ComponentStatus struct {
	Platform        string      `json:"platform"`
	Installed       bool        `json:"installed"`
	Version         string      `json:"version,omitempty"`
	LatestVersion   string      `json:"latest_version,omitempty"`
	UpdateAvailable *bool       `json:"update_available,omitempty"`
	CanRollback     bool        `json:"can_rollback"`
	RollbackVersion string      `json:"rollback_version,omitempty"`
	Busy            bool        `json:"busy"`
	History         []Candidate `json:"history,omitempty"`
}

// 同一宿主的所有实例共享安装目标；维护请求串行，下载期间不占进程管理锁。
var componentLock sync.Mutex
var ErrComponentBusy = errors.New("请先停止全部托管实例并等待组件维护结束")

func (m *Manager) componentBusyLocked() bool {
	if m.closed || m.recoveryRequired {
		return true
	}
	for _, p := range m.instances {
		if p.process != nil || p.status.State != "stopped" && p.status.State != "failed" {
			return true
		}
	}
	return false
}

func (m *Manager) componentStatus(v componentManifest) ComponentStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	return ComponentStatus{Platform: runtime.GOOS + "/" + runtime.GOARCH, Installed: v.Current.Digest != "", Version: v.Current.Version, History: v.History,
		CanRollback: v.Previous.Digest != "", RollbackVersion: v.Previous.Version, Busy: m.componentBusyLocked() || m.maintaining}
}

func (m *Manager) CurrentCandidate() (Candidate, error) {
	_, c, err := m.snapshot()
	return c, err
}

// 只读页面查询会频繁并发调用快照。按二进制与清单的文件元数据缓存结果，
// 未命中时使用阻塞锁而不是 TryLock，避免一次短暂的哈希计算把正常检查误判为忙。
func (m *Manager) snapshotStamp() (string, error) {
	b, err := os.Lstat(m.binary)
	if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	s := "missing"
	if b != nil {
		s = strconv.FormatInt(b.Size(), 10) + ":" + strconv.FormatInt(b.ModTime().UnixNano(), 10)
	}
	f, err := os.Lstat(m.manifestPath())
	if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	if f != nil {
		s += "/" + strconv.FormatInt(f.Size(), 10) + ":" + strconv.FormatInt(f.ModTime().UnixNano(), 10)
	}
	return s, nil
}

func (m *Manager) invalidateSnapshot() {
	m.cacheMu.Lock()
	m.cacheReady = false
	m.cacheMu.Unlock()
}

func (m *Manager) snapshot() (componentManifest, Candidate, error) {
	for {
		stamp, err := m.snapshotStamp()
		if err != nil {
			return componentManifest{}, Candidate{}, err
		}
		m.cacheMu.Lock()
		if m.cacheReady && m.cacheStamp == stamp {
			v, c := m.cacheManifest, m.cacheCandidate
			m.cacheMu.Unlock()
			return v, c, nil
		}
		m.cacheMu.Unlock()
		componentLock.Lock()
		stamp2, err := m.snapshotStamp()
		if err != nil || stamp2 != stamp {
			componentLock.Unlock()
			if err != nil {
				return componentManifest{}, Candidate{}, err
			}
			continue
		}
		v, err := m.inspectComponent()
		var c Candidate
		if err == nil {
			c, err = LocalCandidate(m.binary, v.Current)
		}
		componentLock.Unlock()
		if err != nil {
			return componentManifest{}, Candidate{}, err
		}
		m.cacheMu.Lock()
		m.cacheManifest, m.cacheCandidate, m.cacheStamp, m.cacheReady = v, c, stamp, true
		m.cacheMu.Unlock()
		return v, c, nil
	}
}

func (m *Manager) Component(ctx context.Context, action string) (ComponentStatus, error) {
	return m.component(ctx, action, nil)
}

// 旧维护 API 的 Busy 语义不变：即使下载期间刚启动实例，也不能停掉它。
func (m *Manager) component(ctx context.Context, action string, transport http.RoundTripper) (ComponentStatus, error) {
	var empty ComponentStatus
	if action == "read" {
		v, _, err := m.snapshot()
		if err != nil {
			return empty, err
		}
		return m.componentStatus(v), nil
	}
	if !componentLock.TryLock() {
		return empty, ErrComponentBusy
	}
	defer componentLock.Unlock()
	local, err := m.inspectComponent()
	if err != nil {
		return empty, err
	}
	status := m.componentStatus(local)
	if action == "read" {
		return status, nil
	}
	if action != "check" && action != "rollback" && action != "install" {
		return empty, errors.New("未知 Worker 维护动作")
	}
	if action != "check" && status.Busy {
		return empty, ErrComponentBusy
	}
	var latest Candidate
	if action != "rollback" {
		latest, err = latestComponent(ctx, transport)
		if err != nil {
			return empty, err
		}
		if (local.Current.Tag == latest.Tag || local.Current.Source == "" && local.Current.Version == latest.Version) && local.Current.Digest != latest.Digest {
			return empty, ErrReleaseConflict
		}
		// 独立包的 SDK 版本与随附包的 AMKR 版本不是同一序列。
		available := latest.Digest != local.Current.Digest && (local.Current.Source == SourceIndependent || status.Version == "" || updatecheck.IsNewerVersion(latest.Version, status.Version))
		if action == "check" {
			status.LatestVersion = latest.Version
			status.UpdateAvailable = &available
			if local.Current.Digest == latest.Digest {
				status.Version = latest.Version
			}
			return status, nil
		}
		if !available && latest.Digest != local.Current.Digest {
			return empty, errors.New("拒绝覆盖同版本或更新版本的 Worker")
		}
	}
	if err = m.apply(ctx, action, local, latest, nil, transport); err != nil {
		return empty, err
	}
	v, err := m.inspectComponent()
	if err != nil {
		return empty, err
	}
	return m.componentStatus(v), nil
}

// PerformUpdate 只接收已经从官方来源发现的候选；不能由 HTTP 请求提供 URL 或文件路径。
func (m *Manager) PerformUpdate(ctx context.Context, action string, candidate Candidate, drain func(context.Context) (func(), error)) error {
	if !componentLock.TryLock() {
		return ErrComponentBusy
	}
	defer componentLock.Unlock()
	local, err := m.inspectComponent()
	if err != nil {
		return err
	}
	return m.apply(ctx, action, local, candidate, drain, nil)
}

func (m *Manager) apply(ctx context.Context, action string, local componentManifest, candidate Candidate, drain func(context.Context) (func(), error), transport http.RoundTripper) error {
	defer m.invalidateSnapshot()
	if _, err := os.Lstat(m.journalPath()); !os.IsNotExist(err) {
		return ErrRecoveryRequired
	}
	current, err := LocalCandidate(m.binary, local.Current)
	if err != nil {
		return err
	}
	if current.Digest != local.Current.Digest {
		return ErrReleaseConflict
	}
	local.Current = current
	var staged string
	switch action {
	case "install":
		if !candidate.validRelease() {
			return ErrReleaseConflict
		}
		if m.IsQuarantined(candidate) {
			return ErrQuarantined
		}
		if current.Digest == candidate.Digest {
			return nil
		}
		if current.Tag != "" && current.Tag == candidate.Tag {
			return ErrReleaseConflict
		}
		if candidate.SDKVersion != "" && current.SDKVersion != "" && CompareSDK(candidate.SDKVersion, current.SDKVersion) <= 0 {
			return ErrReleaseConflict
		}
		if err := m.preflightDownload(m.binary); err != nil {
			return err
		}
		staged, err = m.stageInstallDownload(ctx, transport, candidate)
		if err != nil {
			return err
		}
		defer os.Remove(staged)
		candidate, err = StagedCandidate(staged, candidate)
		if err != nil {
			return err
		}
		if current.SDKVersion != "" && (candidate.SDKVersion == "" || CompareSDK(candidate.SDKVersion, current.SDKVersion) < 0) {
			return ErrReleaseConflict
		}
		if current.SDKVersion != "" && candidate.SDKVersion == current.SDKVersion && candidate.Source == SourceBundled {
			return nil
		}
	case "rollback":
		candidate, err = local.rollback(candidate.Digest)
		if err != nil {
			return err
		}
		staged, err = m.stageBackup(candidate)
		if err != nil {
			return err
		}
		defer os.Remove(staged)
	default:
		return errors.New("未知 Worker 维护动作")
	}
	return m.coordinate(ctx, staged, local, candidate, action == "rollback", drain)
}
