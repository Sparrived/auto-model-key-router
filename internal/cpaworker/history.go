package cpaworker

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"time"
)

// Previous 与 8.1 清单双向兼容。历史文件只根据严格校验的摘要派生，不接受清单中的路径。
type componentManifest struct {
	Current  Candidate   `json:"current"`
	Previous Candidate   `json:"previous"`
	History  []Candidate `json:"history,omitempty"`
}

var errFile = errors.New("Worker 文件路径、权限或摘要无效")

// ErrFileInvalid 暴露本地文件/目录/事务状态写入类错误的分类，供上层日志与面板给出准确提示。
var ErrFileInvalid = errFile
var ErrQuarantined = errors.New("该 Worker 已隔离，请先检查故障并手动解除隔离")

func validRecord(v Candidate) bool {
	if !sha256Text.MatchString(v.Digest) {
		return false
	}
	if v.Source != "" {
		return v.validRelease()
	}
	return v.Tag == "" && v.Asset == "" && v.OS == "" && v.Arch == "" && v.Protocol == 0 && (v.Version == "" || stableVersion.MatchString(v.Version)) && (v.AssetVersion == "" || v.AssetVersion == v.Version) && (v.SDKVersion == "" || ValidSDK(v.SDKVersion))
}

func safeDir(path string) bool {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return false
	}
	for {
		info, err := os.Lstat(path)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return false
		}
		parent := filepath.Dir(path)
		if parent == path {
			return true
		}
		path = parent
	}
}

// Windows Defender 和退出中的进程可能短暂持有已关闭的映像；等待时不得先删除旧文件。
func replaceBinary(src, dst, old, newDigest string) error {
	for attempt := 0; ; attempt++ {
		if os.Rename(src, dst) == nil {
			return syncParent(dst)
		}
		if runtime.GOOS != "windows" || attempt == 4 {
			return errFile
		}
		time.Sleep(time.Duration(25<<attempt) * time.Millisecond)
		if d, e := localDigest(src); e != nil || d != newDigest {
			return errFile
		}
		if d, e := localDigest(dst); e != nil || d != old {
			return errFile
		}
	}
}

// Lstat 后再次比对实际打开的文件身份，拒绝链接、设备及无界输入。
func regular(path string, limit int64) (*os.File, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fs.ErrNotExist
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return nil, errFile
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, errFile
	}
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) {
		f.Close()
		return nil, errFile
	}
	return f, nil
}

func localDigest(path string) (string, error) {
	f, err := regular(path, maxWorkerBytes)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer f.Close()
	return componentDigest(f)
}

func readState(path string, v any) error {
	const limit = 128 << 10
	f, err := regular(path, limit)
	if err != nil {
		return err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || len(data) > limit || json.Unmarshal(data, v) != nil {
		return errFile
	}
	return nil
}

func syncParent(path string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	d, err := os.Open(filepath.Dir(path))
	if err != nil {
		return errFile
	}
	defer d.Close()
	if d.Sync() != nil {
		return errFile
	}
	return nil
}

func writeState(path string, v any) error {
	dir := filepath.Dir(path)
	if !safeDir(dir) {
		return errFile
	}
	if info, err := os.Lstat(path); !os.IsNotExist(err) && (err != nil || !info.Mode().IsRegular()) {
		return errFile
	}
	f, err := os.CreateTemp(dir, ".worker-state-*")
	if err != nil {
		return errFile
	}
	defer os.Remove(f.Name())
	if json.NewEncoder(f).Encode(v) != nil || f.Sync() != nil {
		f.Close()
		return errFile
	}
	if f.Close() != nil || os.Rename(f.Name(), path) != nil {
		return errFile
	}
	return syncParent(path)
}

func (m *Manager) backup(v Candidate) string              { return m.binary + ".previous-" + v.Digest }
func (m *Manager) manifestPath() string                   { return m.binary + ".versions.json" }
func (m *Manager) journalPath() string                    { return m.binary + ".transaction.json" }
func (m *Manager) quarantinePath() string                 { return m.binary + ".quarantine.json" }
func (m *Manager) saveManifest(v componentManifest) error { return writeState(m.manifestPath(), v) }

func (m *Manager) inspectComponent() (componentManifest, error) {
	var manifest, saved componentManifest
	if !safeDir(filepath.Dir(m.binary)) || filepath.Clean(m.binary) != m.binary {
		return manifest, errFile
	}
	digest, err := localDigest(m.binary)
	if err != nil {
		return manifest, err
	}
	manifest.Current.Digest = digest
	if err := readState(m.manifestPath(), &saved); errors.Is(err, fs.ErrNotExist) {
		return manifest, nil
	} else if err != nil {
		return manifest, err
	}
	if digest == "" || saved.Current.Digest != digest {
		return manifest, nil
	}
	if !validRecord(saved.Current) || len(saved.History) > 3 {
		return manifest, errFile
	}
	manifest.Current = saved.Current
	for _, v := range append([]Candidate{saved.Previous}, saved.History...) {
		if validRecord(v) && !manifest.contains(v.Digest) {
			if d, err := localDigest(m.backup(v)); err == nil && d == v.Digest {
				manifest.push(v)
			}
		}
	}
	return manifest, nil
}

func (v componentManifest) contains(d string) bool {
	if d == v.Current.Digest {
		return true
	}
	for _, h := range v.History {
		if h.Digest == d {
			return true
		}
	}
	return false
}
func (v *componentManifest) push(h Candidate) {
	if len(v.History) < 3 && validRecord(h) && !v.contains(h.Digest) {
		v.History = append(v.History, h)
		v.Previous = v.History[0]
	}
}
func (v componentManifest) with(next Candidate) componentManifest {
	n := componentManifest{Current: next}
	n.push(v.Current)
	for _, h := range v.History {
		n.push(h)
	}
	return n
}
func (v componentManifest) rollback(d string) (Candidate, error) {
	for _, h := range v.History {
		if d == "" || h.Digest == d {
			return h, nil
		}
	}
	return Candidate{}, errors.New("没有可验证的 Worker 回滚版本")
}

// 仅淘汰本次事务明确引用、已不再需要且仍与原摘要一致的备份。未知文件不扫描、不删除。
func (m *Manager) prune(old, next componentManifest) {
	for _, v := range append([]Candidate{old.Current}, old.History...) {
		if !validRecord(v) || (next.contains(v.Digest) && v.Digest != next.Current.Digest) {
			continue
		}
		if d, err := localDigest(m.backup(v)); err == nil && d == v.Digest {
			_ = os.Remove(m.backup(v))
		}
	}
}

func (m *Manager) stageBackup(v Candidate) (string, error) {
	if !validRecord(v) {
		return "", errFile
	}
	path := m.backup(v)
	if d, err := localDigest(path); err != nil || d != v.Digest {
		return "", errFile
	}
	link := filepath.Join(filepath.Dir(path), ".worker-swap-"+rand.Text())
	if os.Link(path, link) != nil {
		return "", errFile
	}
	return link, nil
}

func (m *Manager) retain(v Candidate) error {
	if v.Digest == "" {
		return nil
	}
	if !validRecord(v) {
		return errFile
	}
	path := m.backup(v)
	if err := os.Link(m.binary, path); err != nil {
		// 断电可能发生在备份建立后、意图日志写入前。仅认可同一个文件的旧硬链接。
		a, e1 := os.Lstat(m.binary)
		b, e2 := os.Lstat(path)
		if !os.IsExist(err) || e1 != nil || e2 != nil || !os.SameFile(a, b) {
			return errFile
		}
	}
	if d, err := localDigest(path); err != nil || d != v.Digest {
		return errFile
	}
	return syncParent(path)
}

func (m *Manager) IsQuarantined(v Candidate) bool {
	var q Candidate
	err := readState(m.quarantinePath(), &q)
	if errors.Is(err, fs.ErrNotExist) {
		return false
	}
	return err != nil || !validRecord(q) || q.Digest == v.Digest || q.Tag != "" && q.Tag == v.Tag || q.SDKVersion != "" && q.SDKVersion == v.SDKVersion
}
func (m *Manager) QuarantinedVersion() string {
	var q Candidate
	if readState(m.quarantinePath(), &q) != nil || !validRecord(q) {
		return ""
	}
	if q.SDKVersion != "" {
		return q.SDKVersion
	}
	if q.Version != "" {
		return q.Version
	}
	return q.Digest
}
func (m *Manager) ClearQuarantine() error {
	if !componentLock.TryLock() {
		return ErrComponentBusy
	}
	defer componentLock.Unlock()
	if _, err := os.Lstat(m.journalPath()); !os.IsNotExist(err) {
		return ErrRecoveryRequired
	}
	if !safeDir(filepath.Dir(m.binary)) {
		return errFile
	}
	var q Candidate
	if err := readState(m.quarantinePath(), &q); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil || !validRecord(q) {
		return errFile
	}
	if os.Remove(m.quarantinePath()) != nil {
		return errFile
	}
	return syncParent(m.binary)
}
