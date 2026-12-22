package cpaworker

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sync"

	"github.com/Sparrived/auto-model-key-router/internal/updatecheck"
)

type ComponentStatus struct {
	Platform        string `json:"platform"`
	Installed       bool   `json:"installed"`
	Version         string `json:"version,omitempty"`
	LatestVersion   string `json:"latest_version,omitempty"`
	UpdateAvailable *bool  `json:"update_available,omitempty"`
	CanRollback     bool   `json:"can_rollback"`
	RollbackVersion string `json:"rollback_version,omitempty"`
	Busy            bool   `json:"busy"`
}

// 同一宿主的所有实例共享安装目标；维护请求串行，下载期间不占进程管理锁。
var componentLock sync.Mutex
var ErrComponentBusy = errors.New("请先停止全部托管实例并等待组件维护结束")

type componentManifest struct {
	Current  componentVersion `json:"current"`
	Previous componentVersion `json:"previous"`
}

// 每次从文件内容识别版本，不能把手工替换过的二进制认作曾经安装的官方版。
func localDigest(path string) (string, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxWorkerBytes {
		return "", errors.New("Worker 路径不是有效的普通文件")
	}
	f, err := os.Open(path)
	if err != nil {
		return "", errors.New("无法读取 Worker 二进制")
	}
	defer f.Close()
	return componentDigest(f)
}

func (m *Manager) componentBusyLocked() bool {
	if m.closed {
		return true
	}
	for _, p := range m.instances {
		if p.process != nil || (p.status.State != "stopped" && p.status.State != "failed") {
			return true
		}
	}
	return false
}

func (m *Manager) inspectComponent() (componentManifest, error) {
	var manifest componentManifest
	if !filepath.IsAbs(m.binary) {
		return manifest, errors.New("Worker 安装位置无效")
	}
	digest, err := localDigest(m.binary)
	if err != nil || digest == "" {
		return manifest, err
	}
	manifest.Current.Digest = digest
	path := m.binary + ".versions.json"
	if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() && info.Size() <= 4096 {
		var saved componentManifest
		if b, err := os.ReadFile(path); err == nil && json.Unmarshal(b, &saved) == nil && saved.Current.Digest == digest {
			if stableVersion.MatchString(saved.Current.Version) {
				manifest.Current = saved.Current
			}
			if sha256Text.MatchString(saved.Previous.Digest) && (saved.Previous.Version == "" || stableVersion.MatchString(saved.Previous.Version)) {
				if prev, err := localDigest(m.backup(saved.Previous)); err == nil && prev == saved.Previous.Digest {
					manifest.Previous = saved.Previous
				}
			}
		}
	}
	return manifest, nil
}

func (m *Manager) componentStatus(v componentManifest) ComponentStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	return ComponentStatus{Platform: runtime.GOOS + "/" + runtime.GOARCH, Installed: v.Current.Digest != "", Version: v.Current.Version,
		CanRollback: v.Previous.Digest != "", RollbackVersion: v.Previous.Version, Busy: m.componentBusyLocked()}
}

func (m *Manager) Component(ctx context.Context, action string) (ComponentStatus, error) {
	return m.component(ctx, action, nil)
}

func (m *Manager) component(ctx context.Context, action string, transport http.RoundTripper) (ComponentStatus, error) {
	var empty ComponentStatus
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
	next := componentManifest{Previous: local.Current}
	var staged string
	if action == "rollback" {
		if !status.CanRollback {
			return empty, errors.New("没有可验证的 Worker 回滚版本")
		}
		next.Current = local.Previous
		// 备份即将被当前版本替换，先保留指向旧文件的硬链接。
		staged, err = componentLink(m.backup(local.Previous))
	} else {
		latest, errLatest := latestComponent(ctx, transport)
		if errLatest != nil {
			return empty, errLatest
		}
		available := latest.Digest != local.Current.Digest && (status.Version == "" || updatecheck.IsNewerVersion(latest.Version, status.Version))
		if action == "check" {
			status.LatestVersion = latest.Version
			status.UpdateAvailable = &available
			if local.Current.Digest == latest.Digest {
				status.Version = latest.Version
			}
			return status, nil
		}
		if !available {
			if latest.Digest != local.Current.Digest {
				return empty, errors.New("拒绝覆盖同版本或更新版本的 Worker")
			}
			local.Current = latest
			if err := m.saveManifest(local); err != nil {
				return empty, err
			}
			return m.componentStatus(local), nil
		}
		next.Current = latest
		staged, err = stageComponent(ctx, transport, m.binary, latest)
	}
	if err != nil {
		return empty, err
	}
	defer os.Remove(staged)
	if err := m.switchComponent(ctx, staged, local, next); err != nil {
		return empty, err
	}
	return m.componentStatus(next), nil
}

// 硬链接不复制大文件，也不会让正在使用的固定路径在替换期间消失。文件系统不支持时拒绝升级。
func componentLink(source string) (string, error) {
	link := filepath.Join(filepath.Dir(source), ".worker-swap-"+rand.Text())
	if os.Link(source, link) != nil {
		return "", errors.New("无法为 Worker 创建回滚链接")
	}
	return link, nil
}

func (m *Manager) backup(v componentVersion) string {
	return m.binary + ".previous-" + v.Digest
}

func (m *Manager) saveManifest(v componentManifest) error {
	f, err := os.CreateTemp(filepath.Dir(m.binary), ".worker-version-*")
	if err != nil {
		return errors.New("无法创建 Worker 版本记录")
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(v)
	if f.Close() != nil || err != nil || os.Rename(f.Name(), m.binary+".versions.json") != nil {
		return errors.New("无法保存 Worker 版本记录")
	}
	return nil
}

func (m *Manager) switchComponent(ctx context.Context, staged string, local, next componentManifest) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.componentBusyLocked() {
		return ErrComponentBusy
	}
	if current, err := localDigest(m.binary); err != nil || current != local.Current.Digest {
		return errors.New("下载期间 Worker 已变更，请重试")
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if digest, err := localDigest(staged); err != nil || digest != next.Current.Digest {
		return errors.New("待切换的 Worker 校验失败")
	}
	// 备份按摘要分名，直到目标替换成功才淘汰旧备份；失败时旧版本仍可回滚。
	backup := m.backup(local.Current)
	created := false
	if local.Current.Digest != "" {
		if err := os.Link(m.binary, backup); err == nil {
			created = true
		} else if digest, err := localDigest(backup); err != nil || digest != local.Current.Digest {
			return errors.New("无法保留 Worker 上一版本")
		}
	}
	if err := m.saveManifest(next); err != nil {
		if created {
			os.Remove(backup)
		}
		return err
	}
	if os.Rename(staged, m.binary) != nil {
		_ = m.saveManifest(local)
		if created {
			os.Remove(backup)
		}
		return errors.New("Worker 替换失败，原程序未变更")
	}
	if local.Previous.Digest != "" && local.Previous.Digest != local.Current.Digest {
		os.Remove(m.backup(local.Previous))
	}
	return nil
}
