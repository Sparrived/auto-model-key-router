// Package autoupdate coordinates the two opt-in update channels. Only public
// artifact identities and bounded, locally generated messages are persisted.
package autoupdate

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
)

var ErrBusy = errors.New("更新任务进行中或策略已改变，请刷新后重试")
var ErrStorage = errors.New("更新状态目录不可用或文件异常，请检查权限与挂载")
var ErrInvalid = errors.New("更新策略或操作无效")

func Directory(config string) string {
	if config == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(config), ".amkr-updates")
}

func PrivateDir(path string) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return ErrStorage
	}
	for parent := path; ; parent = filepath.Dir(parent) {
		fi, e := os.Lstat(parent)
		if e == nil && !fi.IsDir() || e != nil && !os.IsNotExist(e) {
			return ErrStorage
		}
		if parent == filepath.Dir(parent) {
			break
		}
	}
	if os.MkdirAll(path, 0700) != nil {
		return ErrStorage
	}
	fi, e := os.Lstat(path)
	if e != nil || !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 || runtime.GOOS != "windows" && fi.Mode().Perm()&0022 != 0 {
		return ErrStorage
	}
	return nil
}

func TryLock(root string) (func(), error) {
	if PrivateDir(root) != nil {
		return nil, ErrStorage
	}
	path := filepath.Join(root, "update.lock")
	if f, e := os.Lstat(path); e == nil && !f.Mode().IsRegular() {
		return nil, ErrStorage
	}
	f, e := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if e != nil {
		return nil, ErrStorage
	}
	if lock(f) != nil {
		f.Close()
		return nil, ErrBusy
	}
	return func() { _ = f.Close() }, nil
}

func Write(path string, data any) error {
	root := filepath.Dir(path)
	if PrivateDir(root) != nil {
		return ErrStorage
	}
	if f, e := os.Lstat(path); e == nil && !f.Mode().IsRegular() {
		return ErrStorage
	}
	f, e := os.CreateTemp(root, ".state-*")
	if e != nil {
		return ErrStorage
	}
	defer os.Remove(f.Name())
	if json.NewEncoder(f).Encode(data) != nil || f.Sync() != nil {
		f.Close()
		return ErrStorage
	}
	if f.Close() != nil || os.Rename(f.Name(), path) != nil || syncDir(root) != nil {
		return ErrStorage
	}
	return nil
}

func Read(path string, data any) error {
	fi, e := os.Lstat(path)
	if e != nil {
		return e
	}
	if !fi.Mode().IsRegular() || fi.Size() > 128<<10 {
		return ErrStorage
	}
	b, e := os.ReadFile(path)
	if e != nil || json.Unmarshal(b, data) != nil {
		return ErrStorage
	}
	return nil
}

// Gate counts admitted operations, not sockets. A cancellation reopens admission.
type Gate struct {
	mu       sync.Mutex
	active   int
	draining bool
	zero     chan struct{}
}

func (g *Gate) Enter() (func(), bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.draining {
		return nil, false
	}
	g.active++
	return sync.OnceFunc(func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.active--
		if g.active == 0 && g.draining {
			close(g.zero)
		}
	}), true
}
func (g *Gate) State() (int, bool) { g.mu.Lock(); defer g.mu.Unlock(); return g.active, g.draining }
func (g *Gate) Drain(ctx context.Context) (func(), error) {
	g.mu.Lock()
	if g.draining {
		g.mu.Unlock()
		return nil, ErrBusy
	}
	g.draining = true
	g.zero = make(chan struct{})
	ch := g.zero
	if g.active == 0 {
		close(ch)
	}
	g.mu.Unlock()
	resume := sync.OnceFunc(func() { g.mu.Lock(); g.draining = false; g.mu.Unlock() })
	select {
	case <-ctx.Done():
		resume()
		return nil, ctx.Err()
	case <-ch:
		return resume, nil
	}
}
